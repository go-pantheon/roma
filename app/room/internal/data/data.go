package data

import (
	"context"
	"errors"
	"log/slog"

	xmongo "github.com/go-pantheon/fabrica-util/data/db/mongo"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/redis/go-redis/v9"
	mongo "go.mongodb.org/mongo-driver/v2/mongo"
)

func NewMongoClient(c *conf.Data) (mdb *mongo.Database, cleanup func(), err error) {
	return xmongo.New(context.Background(), c.Mongo.Source, c.Mongo.Database)
}

// The directory is a projection. Dial lazily so a cache outage does not
// prevent the shard from serving authoritative commands after a restart.
func NewRedisClient(c *conf.Data) (redis.UniversalClient, func(), error) {
	cfg := c.GetRedis()
	if cfg.GetAddr() == "" {
		return nil, nil, errors.New("room directory requires a Redis address")
	}
	opts := &redis.UniversalOptions{
		Addrs: []string{cfg.Addr}, Password: cfg.Password,
		DialTimeout: cfg.DialTimeout.AsDuration(), WriteTimeout: cfg.WriteTimeout.AsDuration(), ReadTimeout: cfg.ReadTimeout.AsDuration(),
		ContextTimeoutEnabled: true, MaxRetries: -1,
	}
	var index redis.UniversalClient
	if cfg.Cluster {
		index = redis.NewClusterClient(opts.Cluster())
	} else {
		index = redis.NewClient(opts.Simple())
	}
	return index, func() {
		if err := index.Close(); err != nil {
			slog.Error("room directory close failed", "error", err)
		}
	}, nil
}
