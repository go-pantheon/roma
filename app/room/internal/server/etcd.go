package server

import (
	"log/slog"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	etcdclient "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func NewEtcd(conf *conf.Registry) (*etcdclient.Client, func(), error) {
	etcd := conf.GetEtcd()
	client, cleanup, err := ownership.NewRegistryClient(etcd.GetEndpoints(), etcd.GetUsername(), etcd.GetPassword())
	if err != nil {
		return nil, nil, err
	}
	return client, func() {
		if err := cleanup(); err != nil {
			slog.Error("close etcd", "error", err)
		}
	}, nil
}

func NewNode(client *etcdclient.Client, label *conf.Label, _ placement.Shard, _ admission.Probe) (ownership.Node, func(), error) {
	return ownership.StartForSlot(client, label.Profile, label.Service, label.Color, label.Node)
}

func NewDependencies(db *mongo.Database, cache redis.UniversalClient) (admission.Probe, error) {
	return admission.Dependencies(db, "spaces", cache, nil)
}
