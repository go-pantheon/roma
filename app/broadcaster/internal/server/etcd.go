package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const ServiceName = "roma.broadcaster.service"

func NewEtcdClient(c *conf.Registry) (*clientv3.Client, func(), error) {
	etcd := c.GetEtcd()
	client, cleanup, err := ownership.NewRegistryClient(etcd.GetEndpoints(), etcd.GetUsername(), etcd.GetPassword())
	if err != nil {
		return nil, nil, err
	}
	return client, func() {
		if err := cleanup(); err != nil {
			slog.Warn("closing broadcaster registry failed")
		}
	}, nil
}

func ValidateLabel(label *conf.Label) error {
	suffix, ok := strings.CutPrefix(label.GetNode(), "broadcaster-")
	if label.GetService() != ServiceName || !ok || suffix == "" || strings.TrimSpace(suffix) != suffix ||
		strings.ContainsAny(suffix, "/\x00") {
		return errors.New("invalid broadcaster identity")
	}
	return nil
}

// Resolve the caller policy and Redis probe before claiming a boot.
func NewNode(_ *Callers, client *clientv3.Client, label *conf.Label, _ admission.Probe) (ownership.Node, func(), error) {
	if err := ValidateLabel(label); err != nil {
		return nil, nil, err
	}
	return ownership.StartForSlot(client, label.Profile, label.Service, label.Color, label.Node)
}

func NewDependencies(cache redis.UniversalClient) admission.Probe {
	return func(ctx context.Context) error {
		return cache.Ping(ctx).Err()
	}
}
