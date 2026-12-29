package core

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/stretchr/testify/require"
)

type multicastTable struct {
	single    string
	gets      int
	batches   int
	color     string
	uids      []int64
	endpoints []string
	err       error
	onBatch   func()
}

func (*multicastTable) BuildKey(color string, uid int64) string {
	return routetable.Key(serviceName, color, uid)
}

func (r *multicastTable) Get(context.Context, string, int64) (string, error) {
	r.gets++
	return r.single, nil
}

func (r *multicastTable) BatchGet(_ context.Context, color string, uids []int64) ([]string, error) {
	r.batches++
	r.color, r.uids = color, slices.Clone(uids)
	if r.onBatch != nil {
		r.onBatch()
	}
	return r.endpoints, r.err
}

func multicastManager(t *testing.T, table *multicastTable, warm ...int64) *RouteTableManager {
	t.Helper()
	m := &RouteTableManager{routeTable: table, cache: &RouteTableCache{routeTable: table, cacheTTL: 10 * time.Second}}
	for _, uid := range warm {
		endpoint, err := m.GetEndpoint(t.Context(), uid, "blue")
		require.NoError(t, err)
		require.Equal(t, table.single, endpoint)
	}
	return m
}

func TestCurrentEndpointBypassesCachedHint(t *testing.T) {
	t.Parallel()
	table := &multicastTable{single: "old"}
	m := multicastManager(t, table, 17)
	for _, current := range []string{"", "A", "B"} {
		table.single = current
		got, err := m.CurrentEndpoint(t.Context(), 17, "blue")
		require.NoError(t, err)
		require.Equal(t, current, got)
	}
	hint, err := m.GetEndpoint(t.Context(), 17, "blue")
	require.NoError(t, err)
	require.Equal(t, "old", hint)
	require.Equal(t, 4, table.gets)
}

func TestMulticastFullLookup(t *testing.T) {
	t.Parallel()
	for name, warm := range map[string][]int64{
		"cold":  nil,
		"mixed": {3, 2},
		"hot":   {9, 2, 7, 3, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			table := &multicastTable{single: "old", endpoints: []string{"a", "", "b", "a", "b"}}
			m := multicastManager(t, table, warm...)
			uids := []int64{9, 2, 7, 3, 1}
			got, err := m.GetEndpoints(t.Context(), uids, "blue")
			require.NoError(t, err)
			require.Equal(t, 1, table.batches)
			require.Equal(t, "blue", table.color)
			require.Equal(t, []int64{9, 2, 7, 3, 1}, table.uids)
			require.Equal(t, table.uids, uids)
			require.Equal(t, map[string][]int64{"a": {9, 3}, "b": {7, 1}}, got)
			require.Equal(t, len(warm), table.gets)
			require.Equal(t, len(warm), m.cache.GetCacheSize())
		})
	}
}

func TestMulticastRouteIndependentOfOtherRecipients(t *testing.T) {
	t.Parallel()
	for _, cached := range []string{"old", ""} {
		table := &multicastTable{single: cached, endpoints: []string{"new"}}
		m := multicastManager(t, table, 9)
		alone, err := m.GetEndpoints(t.Context(), []int64{9}, "blue")
		require.NoError(t, err)
		require.Equal(t, map[string][]int64{"new": {9}}, alone)
		require.Equal(t, []int64{9}, table.uids)

		table.endpoints = []string{"new", "new"}
		mixed, err := m.GetEndpoints(t.Context(), []int64{2, 9}, "blue")
		require.NoError(t, err)
		require.Equal(t, map[string][]int64{"new": {2, 9}}, mixed)
		require.Equal(t, []int64{2, 9}, table.uids)
		require.Equal(t, 2, table.batches)
	}
}

func TestMulticastIgnoresAndPreservesPushCache(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		table := &multicastTable{single: "old"}
		m := multicastManager(t, table, 9)
		check := func(color, endpoint string, want map[string][]int64) {
			t.Helper()
			table.endpoints = []string{endpoint}
			before := table.batches
			got, err := m.GetEndpoints(t.Context(), []int64{9}, color)
			require.NoError(t, err)
			require.Equal(t, before+1, table.batches)
			require.Equal(t, color, table.color)
			require.Equal(t, []int64{9}, table.uids)
			require.Equal(t, want, got)
		}
		check("blue", "new", map[string][]int64{"new": {9}})
		check("green", "other", map[string][]int64{"other": {9}})
		check("blue", "", map[string][]int64{})
		table.single = "latest"
		time.Sleep(10 * time.Second)
		got, err := m.GetEndpoint(t.Context(), 9, "blue")
		require.NoError(t, err)
		require.Equal(t, "old", got)
		require.Equal(t, 1, table.gets)
		time.Sleep(time.Nanosecond)
		check("blue", "moved", map[string][]int64{"moved": {9}})
		require.Equal(t, 1, m.cache.GetCacheSize())
		got, err = m.GetEndpoint(t.Context(), 9, "blue")
		require.NoError(t, err)
		require.Equal(t, "latest", got)
		require.Equal(t, 2, table.gets)
	})
}

func TestMulticastRejectsInvalidListBeforeLookup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		uids, warm []int64
	}{
		{"empty", nil, nil},
		{"zero", []int64{9, 0}, nil},
		{"negative", []int64{9, -1}, nil},
		{"duplicate_cold", []int64{9, 2, 9}, nil},
		{"duplicate_mixed", []int64{9, 2, 9}, []int64{9}},
		{"duplicate_hot", []int64{9, 2, 9}, []int64{9, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			table := &multicastTable{single: "old"}
			m := multicastManager(t, table, tc.warm...)
			got, err := m.GetEndpoints(t.Context(), tc.uids, "blue")
			require.Error(t, err)
			require.Nil(t, got)
			require.Zero(t, table.batches)
			require.Equal(t, len(tc.warm), table.gets)
		})
	}
}

func TestMulticastFailsWithoutPartialRoutes(t *testing.T) {
	t.Parallel()
	readErr := errors.New("batch unavailable")
	for _, tc := range []struct {
		name         string
		endpoints    []string
		warm         []int64
		batchErr     error
		cancelBefore bool
		cancelDuring bool
	}{
		{name: "canceled_before", endpoints: []string{"a", "b"}, cancelBefore: true},
		{name: "canceled_during", endpoints: []string{"a", "b"}, cancelDuring: true},
		{name: "read_error_hot", endpoints: []string{"a", "b"}, warm: []int64{9, 2}, batchErr: readErr},
		{name: "read_error_mixed", endpoints: []string{"a", "b"}, warm: []int64{9}, batchErr: readErr},
		{name: "too_few", endpoints: []string{"a"}},
		{name: "too_many", endpoints: []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			table := &multicastTable{single: "old", endpoints: tc.endpoints, err: tc.batchErr}
			m := multicastManager(t, table, tc.warm...)
			wantCalls := 1
			if tc.cancelBefore {
				cancel()
				wantCalls = 0
			}
			if tc.cancelDuring {
				table.onBatch = cancel
			}
			got, err := m.GetEndpoints(ctx, []int64{9, 2}, "blue")
			require.Error(t, err)
			if tc.cancelBefore || tc.cancelDuring {
				require.ErrorIs(t, err, context.Canceled)
			}
			if tc.batchErr != nil {
				require.ErrorIs(t, err, tc.batchErr)
			}
			require.Nil(t, got)
			require.Equal(t, wantCalls, table.batches)
			require.Equal(t, len(tc.warm), table.gets)
		})
	}
}
