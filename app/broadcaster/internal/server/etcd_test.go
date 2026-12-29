package server

import (
	"context"
	"testing"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestBroadcasterIdentity(t *testing.T) {
	t.Parallel()
	for _, label := range []*conf.Label{
		nil,
		{Service: "roma.player.service", Node: "broadcaster-1"},
		{Service: "roma.broadcaster.service.extra", Node: "broadcaster-1"},
		{Service: ServiceName, Node: "player-1"},
		{Service: ServiceName, Node: ""},
		{Service: ServiceName, Node: "broadcaster"},
		{Service: ServiceName, Node: "broadcaster-"},
		{Service: ServiceName, Node: "broadcaster- "},
		{Service: ServiceName, Node: "broadcaster-a/b"},
	} {
		require.Error(t, ValidateLabel(label))
		_, _, err := NewNode(nil, nil, label, nil)
		require.EqualError(t, err, "invalid broadcaster identity")
	}
	require.NoError(t, ValidateLabel(&conf.Label{Service: "roma.broadcaster.service", Node: "broadcaster-0"}))
}

func TestSingleRegistryEndpoint(t *testing.T) {
	t.Parallel()
	for _, eps := range [][]string{nil, {""}, {" "}, {"a:2379", "b:2379"}} {
		client, _, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: eps}})
		require.Error(t, err)
		require.Nil(t, client)
	}
}

type pingClient struct {
	redis.UniversalClient
	err error
}

func (c *pingClient) Ping(ctx context.Context) *redis.StatusCmd {
	cmd := redis.NewStatusCmd(ctx, "ping")
	cmd.SetErr(c.err)
	return cmd
}

func TestRedisAdmissionProbe(t *testing.T) {
	t.Parallel()
	cache := new(pingClient)
	probe := NewDependencies(cache)
	gate := admission.New(new(drainNode))
	for _, failure := range []error{nil, context.DeadlineExceeded, nil} {
		cache.err = failure
		gate.Refresh(t.Context(), probe)
		require.Equal(t, failure == nil, gate.Ready())
	}
}
