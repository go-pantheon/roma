package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func (r *roomMongoRepo) Load(ctx context.Context, id int64) (space.State, error) {
	s, err := r.read(ctx, id)
	if err == nil {
		r.project(ctx, s)
	}
	return s, err
}

// read does not modify the directory during pagination.
func (r *roomMongoRepo) read(ctx context.Context, id int64) (space.State, error) {
	var s space.State
	err := r.spaces.FindOne(ctx, bson.M{"_id": id}).Decode(&s)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return space.State{}, space.ErrMissing
	}
	return s, err
}

func (r *roomMongoRepo) Commit(ctx context.Context, prev int64, s space.State) error {
	if s.ID <= 0 || prev < 0 || s.Version <= prev {
		return space.ErrInvalid
	}
	if prev == 0 {
		_, err := r.spaces.InsertOne(ctx, s)
		if mongo.IsDuplicateKeyError(err) {
			return space.ErrConflict
		}
		if err == nil {
			r.project(ctx, s)
		}
		return err
	}
	res, err := r.spaces.ReplaceOne(ctx, bson.M{"_id": s.ID, "version": prev}, s)
	if err != nil {
		return err
	}
	if res.MatchedCount != 1 {
		return space.ErrConflict
	}
	if s.Closed {
		r.project(ctx, s)
	}
	return nil
}

// Equal scores and padded decimal members preserve every bit of an int64 ID.
func member(id int64) string { return fmt.Sprintf("%019d", id) }

// Project only committed data. A cache outage cannot revoke a successful
// primary write. A direct load (including a retried create) repairs the index.
func (r *roomMongoRepo) project(ctx context.Context, s space.State) {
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
			n, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return nil, err
			}
			s, err := r.read(ctx, n)
			if errors.Is(err, space.ErrMissing) || err == nil && s.Closed {
				if err := r.index.ZRem(ctx, r.key, id).Err(); err != nil {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			if offset > 0 {
				offset--
				continue
			}
			out = append(out, space.State{ID: s.ID, Owner: s.Owner, Kind: s.Kind, CreatedAt: s.CreatedAt})
		}
	}
	return out, nil
}
