package server

import (
	"log/slog"

	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	etcdclient "go.etcd.io/etcd/client/v3"
)

func NewEtcd(conf *conf.Registry) (*etcdclient.Client, func(), error) {
	client, err := etcdclient.New(etcdclient.Config{
		Endpoints: conf.Etcd.Endpoints,
		Username:  conf.Etcd.Username,
		Password:  conf.Etcd.Password,
	})
	if err != nil {
		return nil, nil, err
	}
	return client, func() {
		if err := client.Close(); err != nil {
			slog.Error("close etcd", "error", err)
		}
	}, nil
}

func NewRegistrar(client *etcdclient.Client) registry.Registrar { return etcd.New(client) }
