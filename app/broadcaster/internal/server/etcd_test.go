package server

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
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
	t.Setenv(ownership.EtcdClusterIDEnv, "")
	require.NoError(t, os.Unsetenv(ownership.EtcdClusterIDEnv))

	for _, eps := range [][]string{nil, {""}, {" "}, {"a:2379", "b:2379"}} {
		client, _, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: eps}})
		require.Error(t, err)
		require.Nil(t, client)
	}
	client, cleanup, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}})
	require.NoError(t, err)
	require.NotNil(t, client)
	cleanup()

	for _, badID := range []string{"", "0", "01", "bad"} {
		t.Setenv(ownership.EtcdClusterIDEnv, badID)
		client, _, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"10.0.0.1:2379"}}})
		require.Error(t, err, "badID=%q", badID)
		require.Nil(t, client)
	}

	t.Setenv(ownership.EtcdClusterIDEnv, "42")
	for _, bad := range [][]string{
		nil,
		{"127.0.0.1:2379"},
		{"[::1]:2379"},
		{"localhost:2379"},
		{"10.0.0.1:2379", "10.0.0.1:2379"},
	} {
		client, _, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: bad}})
		require.Error(t, err, "bad=%v", bad)
		require.Nil(t, client)
	}

	sixteen := make([]string, 16)
	for i := range sixteen {
		sixteen[i] = fmt.Sprintf("10.0.0.%d:2379", i+1)
	}
	client, cleanup, err = NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: sixteen}})
	require.NoError(t, err)
	require.Equal(t, sixteen, client.Endpoints())
	cleanup()

	seventeen := append(append([]string(nil), sixteen...), "10.0.0.17:2379")
	client, _, err = NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: seventeen}})
	require.Error(t, err)
	require.Nil(t, client)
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
