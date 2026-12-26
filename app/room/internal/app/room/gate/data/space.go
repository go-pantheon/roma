package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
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
	var s space.State
	if decodeErr := bson.Unmarshal(raw, &s); decodeErr != nil {
		// A malformed acquired snapshot must never leave a live unreachable owner.
		if err == nil {
			r.node.Retire()
		}
		return ownership.Token{}, space.State{}, decodeErr
	}
	return t, s, err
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
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	var err error
	if s.Closed {
		err = r.index.ZRem(ctx, r.key, member(s.ID)).Err()
	} else {
		err = r.index.ZAddNX(ctx, r.key, redis.Z{Member: member(s.ID)}).Err()
	}
	if err != nil {
		slog.ErrorContext(ctx, "room projection pending", "id", s.ID, "error", err)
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
