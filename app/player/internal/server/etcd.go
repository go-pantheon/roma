package server

import (
	"log/slog"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"google.golang.org/grpc"
)

func NewEtcdClient(c *conf.Registry) (*clientv3.Client, func(), error) {
	client, err := clientv3.New(clientv3.Config{
		MaxUnaryRetries: 1,
		DialOptions:     []grpc.DialOption{grpc.WithDisableRetry()},
		Endpoints:       c.Etcd.Endpoints, Username: c.Etcd.Username, Password: c.Etcd.Password,
	})
	if err != nil {
		return nil, nil, err
	}
	return client, func() {
		if err := client.Close(); err != nil {
			slog.Warn("closing player registry failed", "error", err)
		}
	}, nil
}

func NewNode(client *clientv3.Client, label *conf.Label, _ admission.Probe) (ownership.Node, func(), error) {
	return ownership.StartForSlot(client, label.Profile, label.Service, label.Color, label.Node)
}

func NewDependencies(db *mongo.Database, cache redis.UniversalClient, postgres *pg.DB) (admission.Probe, error) {
	return admission.Dependencies(db, "user", cache, postgres.PingContext)
}
