package server

import (
	"log/slog"

	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/ownership"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func NewEtcdClient(c *conf.Registry) (*clientv3.Client, func(), error) {
	client, err := clientv3.New(clientv3.Config{
		Endpoints: c.Etcd.Endpoints, Username: c.Etcd.Username, Password: c.Etcd.Password,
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

func NewNode(client *clientv3.Client, label *conf.Label) (ownership.Node, func(), error) {
	return ownership.Start(client, label.Profile, label.Service, label.Color)
}

func NewRegistrar(client *clientv3.Client) registry.Registrar {
	return etcd.New(client)
}
