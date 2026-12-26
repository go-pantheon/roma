package client

import (
	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func NewDiscovery(client *clientv3.Client) registry.Discovery {
	return etcd.New(client)
}
