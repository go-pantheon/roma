package data

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/user/directory"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func NewUserMongoRepo(data *mongo.Database, node ownership.Node, db *pg.DB) (domain.UserRepo, error) {
	coll := data.Collection("user")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "sid", Value: 1}}},
	})
	if err != nil {
		return nil, err
	}
	index := directory.New(db, data.Name())
	if err := index.Init(ctx); err != nil {
		return nil, err
	}
	return &playerStore{UserRepo: ownership.NewStore(coll, "id", node), index: index}, nil
}

type playerStore struct {
	domain.UserRepo
	index interface {
		Register(context.Context, int64) error
		Publish(context.Context, int64, int64, string) error
	}
	names sync.Map // activation token -> last confirmed Mongo name
}

func (s *playerStore) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	t, raw, err := s.UserRepo.Acquire(ctx, id, create)
	if err != nil {
		return t, raw, err
	}
	initializing, _ := raw.Lookup("initializing").BooleanOK()
	if initializing && create != nil {
		// Register only a won reservation, before the first business commit.
		if err := s.index.Register(ctx, id); err != nil {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			v, _ := raw.Lookup("version").AsInt64OK()
			return ownership.Token{}, nil, errors.Join(err, s.UserRepo.Release(release, id, t, v))
		}
	} else if name, ok := raw.Lookup("modules", "basic", "basic", "name").StringValueOK(); ok {
		s.names.Store(t, name)
	}
	return t, raw, nil
}

func (s *playerStore) Release(ctx context.Context, id int64, t ownership.Token, v int64) error {
	defer s.names.Delete(t)
	return s.UserRepo.Release(ctx, id, t, v)
}

func (s *playerStore) Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	if err := s.UserRepo.Save(ctx, id, t, version, set); err != nil {
		s.names.Delete(t)
		return err
	}
	// Preserve the confirmed result even if the projection fails. The directory
	// will rediscover the committed snapshot by ID on a later list request.
	modules, _ := set["modules"].(bson.M)
	basic, _ := modules["basic"].(bson.M)
	p, _ := basic["basic"].(*dbv1.UserBasicProto)
	if p == nil {
		return nil
	}
	if old, ok := s.names.Load(t); ok && old == p.Name {
		return nil
	}
	if !s.Valid(t) {
		return nil
	}
	s.names.Store(t, p.Name)
	project, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := s.index.Publish(project, id, version+1, p.Name); err != nil {
		slog.WarnContext(ctx, "player directory update pending", "id", id, "version", version+1)
	}
	return nil
}
