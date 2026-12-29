package server

import (
	"fmt"
	"os"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestNewEtcdClientRegistryEndpoints(t *testing.T) {
	if _, set := os.LookupEnv(ownership.EtcdClusterIDEnv); set {
		t.Setenv(ownership.EtcdClusterIDEnv, "")
		require.NoError(t, os.Unsetenv(ownership.EtcdClusterIDEnv))
	}

	for _, eps := range [][]string{nil, {""}, {" "}, {"10.0.0.1:2379", "10.0.0.2:2379"}} {
		client, _, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: eps}})
		require.Error(t, err, "legacy eps=%v", eps)
		require.Nil(t, client)
	}

	client, cleanup, err := NewEtcdClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}})
	require.NoError(t, err)
	require.NotNil(t, client)
	cleanup()

	for _, badID := range []string{"", "0", "01", "not-a-number"} {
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
