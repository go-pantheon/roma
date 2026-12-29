package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (r *roomMongoRepo) Acquire(ctx context.Context, id int64, create bool) (ownership.Token, space.State, error) {
	var seed bson.M
	if create {
		seed = bson.M{"version": int64(0), "closed": false}
	}
	t, raw, err := r.owner.Acquire(ctx, id, seed)
	if err != nil && !errors.Is(err, ownership.ErrClosed) {
		return t, space.State{}, err
	}
	// Store validates the key, version and ownership on both paths. Decode
	// only the returned image, which may include a final old-owner save.
	version := raw.Lookup("version").AsInt64()
	s, ok := decodeRoom(raw, id, version, errors.Is(err, ownership.ErrClosed))
	if ok {
		return t, s, err
	}
	invalid := fmt.Errorf("invalid room snapshot for id %d", id)
	if err == nil {
		// The acquisition outlives its caller. Store bounds release and recovery.
		if releaseErr := r.owner.Release(context.WithoutCancel(ctx), id, t, version); releaseErr != nil {
			r.node.Retire()
			return ownership.Token{}, space.State{}, errors.Join(invalid, releaseErr)
		}
	}
	return ownership.Token{}, space.State{}, invalid
}

func decodeRoom(raw bson.Raw, id, version int64, tombstone bool) (space.State, bool) {
	closed, ok := raw.Lookup("closed").BooleanOK()
	if !ok || closed != tombstone {
		return space.State{}, false
	}
	s := space.State{ID: id, Version: version, Closed: closed}
	if version == 0 {
		// Only an uncommitted reservation may omit the business snapshot.
		for _, field := range []string{"kind", "owner", "createdat", "members", "requests", "invitees"} {
			if raw.Lookup(field).Type != 0 {
				return space.State{}, false
			}
		}
		return s, !closed && raw.Lookup("ownership", "commit").Type == 0 && raw.Lookup("ownership", "digest").Type == 0
	}
	s.Kind, _ = raw.Lookup("kind").Int64OK()
	s.Owner, _ = raw.Lookup("owner").Int64OK()
	s.CreatedAt, ok = raw.Lookup("createdat").Int64OK()
	if !ok || s.Kind <= 0 || s.Owner <= 0 {
		return space.State{}, false
	}
	if s.Members, ok = roomList(raw.Lookup("members"), roomMember); !ok {
		return space.State{}, false
	}
	if s.Requests, ok = roomList(raw.Lookup("requests"), roomUID); !ok {
		return space.State{}, false
	}
	if s.Invitees, ok = roomList(raw.Lookup("invitees"), roomUID); !ok {
		return space.State{}, false
	}
	return s, !closed || len(s.Members)+len(s.Requests)+len(s.Invitees) == 0
}

func roomList[T any](v bson.RawValue, decode func(bson.RawValue) (T, bool)) ([]T, bool) {
	// Save encodes nil slices as explicit BSON null. Missing keys are invalid.
	if v.Type == bson.TypeNull {
		return nil, true
	}
	array, ok := v.ArrayOK()
	if !ok {
		return nil, false
	}
	values, err := array.Values()
	if err != nil {
		return nil, false
	}
	out := make([]T, len(values))
	for i, value := range values {
		if out[i], ok = decode(value); !ok {
			return nil, false
		}
	}
	return out, true
}

func roomUID(v bson.RawValue) (int64, bool) {
	uid, ok := v.Int64OK()
	return uid, ok && uid > 0
}

func roomMember(v bson.RawValue) (space.Member, bool) {
	doc, ok := v.DocumentOK()
	if !ok {
		return space.Member{}, false
	}
	uid, valid := roomUID(doc.Lookup("uid"))
	joinedAt, present := doc.Lookup("joinedat").Int64OK()
	return space.Member{UID: uid, JoinedAt: joinedAt}, valid && present
}

func (r *roomMongoRepo) Valid(t ownership.Token) bool { return r.owner.Valid(t) }

func (r *roomMongoRepo) Release(ctx context.Context, id int64, t ownership.Token, v int64) error {
	return r.owner.Release(ctx, id, t, v)
}

func (r *roomMongoRepo) Save(ctx context.Context, t ownership.Token, s space.State) error {
	if s.ID <= 0 || s.Kind <= 0 || s.Owner <= 0 || s.Version < 0 || s.Version == 0 && s.Closed {
		return space.ErrInvalid
	}
	return r.owner.Save(ctx, s.ID, t, s.Version, bson.M{
		"kind": s.Kind, "owner": s.Owner, "createdat": s.CreatedAt, "members": s.Members,
		"requests": s.Requests, "invitees": s.Invitees, "closed": s.Closed,
	})
}

// read does not modify the directory during pagination.
func (r *roomMongoRepo) read(ctx context.Context, id int64) (space.State, error) {
	projection := bson.M{"_id": 1, "version": 1, "closed": 1, "ownership": 1, "kind": 1, "owner": 1, "createdat": 1}
	raw, err := r.spaces.FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(projection)).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return space.State{}, space.ErrMissing
	}
	if err != nil {
		return space.State{}, err
	}
	closed, hasClosed := raw.Lookup("closed").BooleanOK()
	version := raw.Lookup("version")
	if closed || (version.Type == bson.TypeInt64 || version.Type == bson.TypeInt32) && version.AsInt64() == 0 {
		return space.State{}, space.ErrMissing
	}
	owner, _ := raw.Lookup("owner").Int64OK()
	kind, _ := raw.Lookup("kind").Int64OK()
	createdAt, hasCreatedAt := raw.Lookup("createdat").Int64OK()
	if !hasClosed || owner <= 0 || kind <= 0 || !hasCreatedAt || !ownership.ValidSavedSnapshot(raw, "_id", id) {
		return space.State{}, fmt.Errorf("invalid room snapshot for id %d", id)
	}
	return space.State{ID: id, Owner: owner, Kind: kind, CreatedAt: createdAt}, nil
}

// Equal scores and padded decimal members preserve every bit of an int64 ID.
func member(id int64) string { return fmt.Sprintf("%019d", id) }

// Project only committed data. A cache outage cannot revoke a successful
// primary write. Cold loads, explicit creates and periodic repair restore the index.
func (r *roomMongoRepo) Project(ctx context.Context, t ownership.Token, s space.State) {
	if s.Version <= 0 || !r.Valid(t) {
		return
	}
	r.projectIndex(ctx, s)
}

func (r *roomMongoRepo) projectIndex(ctx context.Context, s space.State) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	var err error
	if s.Closed {
		err = r.index.ZRem(ctx, r.key, member(s.ID)).Err()
	} else {
		err = r.index.ZAddNX(ctx, r.key, redis.Z{Member: member(s.ID)}).Err()
	}
	if err != nil {
		slog.Error("room projection pending", "kind", sli.ClassifyError(err))
	}
}

func (r *roomMongoRepo) List(ctx context.Context, offset, limit int64) ([]space.State, error) {
	if offset < 0 || limit <= 0 || limit > 100 || offset > 1000000 {
		return nil, space.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := make([]space.State, 0, limit)
	// Count only confirmed open rooms towards the offset. Pruning a stale
	// member cannot shift the next candidate behind the cursor.
	cursor := "-"
	for int64(len(out)) < limit {
		count := min(int64(100), offset+limit-int64(len(out)))
		ids, err := r.index.ZRangeByLex(ctx, r.key, &redis.ZRangeBy{Min: cursor, Max: "+", Count: count}).Result()
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			cursor = "(" + id
			s, err := r.candidate(ctx, id)
			if err != nil {
				return nil, err
			}
			if s.ID == 0 {
				continue
			}
			if offset > 0 {
				offset--
				continue
			}
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *roomMongoRepo) candidate(ctx context.Context, id string) (space.State, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return space.State{}, err
	}
	s, err := r.read(ctx, n)
	if errors.Is(err, space.ErrMissing) {
		if !r.node.Valid() {
			return space.State{}, ownership.ErrFenced
		}
		return space.State{}, r.index.ZRem(ctx, r.key, id).Err()
	}
	return s, err
}
