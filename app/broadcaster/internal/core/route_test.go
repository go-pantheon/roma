package core

import (
	"context"
	"testing"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	redisgo "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type routeClient struct {
	redisgo.UniversalClient
	endpoint string
	gets     []string
	batches  [][]string
}

func (c *routeClient) Get(_ context.Context, key string) *redisgo.StringCmd {
	c.gets = append(c.gets, key)
	return redisgo.NewStringResult(c.endpoint, nil)
}

func (c *routeClient) MGet(_ context.Context, keys ...string) *redisgo.SliceCmd {
	c.batches = append(c.batches, keys)
	return redisgo.NewSliceResult([]any{"a", nil, "a"}, nil)
}

func TestRouteTableManagerWithoutCache(t *testing.T) {
	t.Parallel()
	client := &routeClient{}
	m, cleanup := NewRouteTableManager(client)
	t.Cleanup(cleanup)
	require.Nil(t, m.cache)

	for _, endpoint := range []string{"old", "new"} {
		client.endpoint = endpoint
		got, err := m.GetEndpoint(t.Context(), 9, "blue")
		require.NoError(t, err)
		require.Equal(t, endpoint, got)
	}

	got, err := m.GetEndpoints(t.Context(), []int64{9, 2, 7}, "blue")
	require.NoError(t, err)
	require.Equal(t, map[string][]int64{"a": {9, 7}}, got)
	key := func(uid int64) string { return routetable.Key("janus.gate.interface", "blue", uid) }
	require.Equal(t, []string{key(9), key(9)}, client.gets)
	require.Equal(t, [][]string{{key(9), key(2), key(7)}}, client.batches)
	require.NoError(t, m.Stop(t.Context()))
}

func TestMulticastUsesManagerRouteTable(t *testing.T) {
	t.Parallel()
	hints := &multicastTable{single: "old", endpoints: []string{"old"}}
	m := multicastManager(t, hints, 9)
	current := &multicastTable{endpoints: []string{"new"}}
	m.routeTable = current

	got, err := m.GetEndpoints(t.Context(), []int64{9}, "blue")
	require.NoError(t, err)
	require.Equal(t, map[string][]int64{"new": {9}}, got)
	require.Equal(t, 1, current.batches)
	require.Zero(t, hints.batches)
}
