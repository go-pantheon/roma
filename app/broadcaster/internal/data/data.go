package data

import (
	xredis "github.com/go-pantheon/fabrica-util/data/redis"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/redis/go-redis/v9"
)

func NewRedisClient(c *conf.Data) (rdb redis.UniversalClient, cleanup func(), err error) {
	if c.Redis.Cluster {
		return withPublishHook(xredis.NewCluster(&redis.ClusterOptions{
			Addrs:                 []string{c.Redis.Addr},
			Password:              c.Redis.Password,
			ContextTimeoutEnabled: true,
			DialTimeout:           c.Redis.DialTimeout.AsDuration(),
			WriteTimeout:          c.Redis.WriteTimeout.AsDuration(),
			ReadTimeout:           c.Redis.ReadTimeout.AsDuration(),
		}))
	}

	return withPublishHook(xredis.NewStandalone(&redis.Options{
		Addr:                  c.Redis.Addr,
		Password:              c.Redis.Password,
		ContextTimeoutEnabled: true,
		DialTimeout:           c.Redis.DialTimeout.AsDuration(),
		WriteTimeout:          c.Redis.WriteTimeout.AsDuration(),
		ReadTimeout:           c.Redis.ReadTimeout.AsDuration(),
	}))
}

func withPublishHook(client redis.UniversalClient, cleanup func(), err error) (redis.UniversalClient, func(), error) {
	if err == nil {
		client.AddHook(publishPipelineNoRetryHook{})
	}
	return client, cleanup, err
}
