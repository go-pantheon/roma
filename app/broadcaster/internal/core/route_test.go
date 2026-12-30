package core

import (
	"context"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/roma/pkg/startup"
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

type mapRouteClient struct {
	redisgo.UniversalClient
	values  map[string]string
	gets    []string
	batches [][]string
}

func (c *mapRouteClient) Get(_ context.Context, key string) *redisgo.StringCmd {
	c.gets = append(c.gets, key)
	val, ok := c.values[key]
	if !ok {
		return redisgo.NewStringResult("", redisgo.Nil)
	}
	return redisgo.NewStringResult(val, nil)
}

func (c *mapRouteClient) MGet(_ context.Context, keys ...string) *redisgo.SliceCmd {
	c.batches = append(c.batches, append([]string(nil), keys...))
	res := make([]any, len(keys))
	for i, key := range keys {
		if val, ok := c.values[key]; ok {
			res[i] = val
		}
	}
	return redisgo.NewSliceResult(res, nil)
}

func TestRouteTableManagerMultiSIDIsolation(t *testing.T) {
	t.Parallel()

	// Single-server mode (including explicit SID 7) keeps legacy janus.gate.interface.
	name, err := GateServiceName(startup.ServerID(1), false)
	require.NoError(t, err)
	require.Equal(t, "janus.gate.interface", name)

	name, err = GateServiceName(startup.ServerID(7), false)
	require.NoError(t, err)
	require.Equal(t, "janus.gate.interface", name)

	// Multi-SID mode namespaces every SID (including 1) under janus.gate.interface.sid.<N>.
	name, err = GateServiceName(startup.ServerID(1), true)
	require.NoError(t, err)
	require.Equal(t, "janus.gate.interface.sid.1", name)

	name, err = GateServiceName(startup.ServerID(7), true)
	require.NoError(t, err)
	require.Equal(t, "janus.gate.interface.sid.7", name)

	for _, bad := range []Scope{
		{MultiSID: true, SID: 0, Color: "blue"},
		{MultiSID: true, SID: -1, Color: "blue"},
		{MultiSID: false, SID: -1},
	} {
		_, _, err := NewRouteTableManagerWithScope(&mapRouteClient{}, bad)
		require.ErrorIs(t, err, startup.ErrInvalidServerID)
	}
	require.Error(t, Scope{MultiSID: true, SID: 1, Color: ""}.Validate())
	require.Error(t, Scope{MultiSID: true, SID: 1, Color: " blue "}.Validate())

	// Shared Redis store with same color + same UID online on SID 1, SID 7, and legacy single-server simultaneously.
	shared := &mapRouteClient{
		values: map[string]string{
			routetable.Key("janus.gate.interface", "blue", 17):       "gate-single",
			routetable.Key("janus.gate.interface.sid.1", "blue", 17): "gate-s1",
			routetable.Key("janus.gate.interface.sid.7", "blue", 17): "gate-s7",
		},
	}

	mSingle7, stopSingle7, err := NewRouteTableManagerWithScope(shared, Scope{MultiSID: false, SID: 7, Color: "blue"})
	require.NoError(t, err)
	t.Cleanup(stopSingle7)

	m1, stop1, err := NewRouteTableManagerWithScope(shared, MultiSIDScope(1, "blue"))
	require.NoError(t, err)
	t.Cleanup(stop1)

	m7, stop7, err := NewRouteTableManagerWithScope(shared, MultiSIDScope(7, "blue"))
	require.NoError(t, err)
	t.Cleanup(stop7)

	gotSingle, err := mSingle7.CurrentEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "gate-single", gotSingle)

	got1, err := m1.CurrentEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "gate-s1", got1)

	got7, err := m7.CurrentEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "gate-s7", got7)

	batch1, err := m1.GetEndpoints(t.Context(), []int64{17, 99}, "blue")
	require.NoError(t, err)
	require.Equal(t, map[string][]int64{"gate-s1": {17}}, batch1)

	batch7, err := m7.GetEndpoints(t.Context(), []int64{17, 99}, "blue")
	require.NoError(t, err)
	require.Equal(t, map[string][]int64{"gate-s7": {17}}, batch7)

	// Optional cache keys are also isolated by SID namespace.
	cache1 := NewRouteTableCache(m1.routeTable, "", time.Minute)
	cache7 := NewRouteTableCache(m7.routeTable, "", time.Minute)
	require.Equal(t, routetable.Key("janus.gate.interface.sid.1", "blue", 17), cache1.BuildKey("blue", 17))
	require.Equal(t, routetable.Key("janus.gate.interface.sid.7", "blue", 17), cache7.BuildKey("blue", 17))
	m1.cache, m7.cache = cache1, cache7
	cached1, err := m1.GetEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "gate-s1", cached1)
	cached7, err := m7.GetEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "gate-s7", cached7)
}
