package gate_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
)

func TestCapacityRoma(t *testing.T) {
	t.Parallel()
	if os.Getenv("PAIR_MODE") == "real" {
		realCapacity(t)
		return
	}
	require.Equal(t, "memory", os.Getenv("PAIR_MODE"))
	b := memoryBackend()
	node, directory := b.create("A")
	// Registered first to inspect the store after gRPC and runtime shutdown.
	t.Cleanup(func() {
		r, err := b.load(context.Background())
		require.NoError(t, err)
		require.Positive(t, r.CreatedAt)
		want := space.State{
			ID: 72, Kind: 4, Owner: 17, Version: 1, CreatedAt: r.CreatedAt,
			Members: []space.Member{{UID: 17, JoinedAt: r.CreatedAt}},
		}
		require.Equal(t, want, r.State)
		require.EqualValues(t, 1, r.T.Epoch)
		require.Empty(t, r.T.Boot)
		require.Empty(t, r.T.Activation)
	})
	signal(t, "ready", serve(t, node, directory))
	sampleUntilStop(t, "roma")
}

func waitCapacity(t *testing.T, name string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat("roma.stop"); err == nil {
			t.Fatal("stopped before", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if ready() {
			return
		}
	}
	t.Fatal("timeout waiting for", name)
}

func realCapacity(t *testing.T) {
	t.Helper()
	profile := os.Getenv("CAPACITY_PROFILE")
	rooms := map[string]int{"spread": 16, "hot": 2}[profile]
	require.Positive(t, rooms)
	created := make([]int64, rooms)
	s := new(stores)
	report := map[string]any{"rooms": rooms}
	ok := t.Run("storage", func(t *testing.T) {
		s.open(t)
		ok := t.Run("node", func(t *testing.T) {
			node, stop, err := ownership.Start(s.etcd, s.db.Name(), "roma.room.service", "blue")
			require.NoError(t, err)
			t.Cleanup(stop)
			ep := serve(t, node, data.NewRoomMongoRepo(s.db, s.cache, node))
			signal(t, "ready", ep)
			waitCapacity(t, "room creation", func() bool {
				count, err := s.cache.ZCard(t.Context(), "pantheon:rooms:"+s.db.Name()).Result()
				require.NoError(t, err)
				require.LessOrEqual(t, count, int64(rooms))
				return count == int64(rooms)
			})
			activations := make([]string, rooms)
			s.verify(t, ep.Boot, created, activations)
			var times []int64
			waitCapacity(t, "warm", func() bool {
				raw, err := os.ReadFile("warm")
				if errors.Is(err, os.ErrNotExist) {
					return false
				}
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &times))
				return true
			})
			require.Equal(t, created, times)
			require.True(t, node.Valid())
			s.measure(t, report)
			require.True(t, node.Valid())
			s.verify(t, ep.Boot, created, activations)
		})
		require.True(t, ok)
		// serve drains before the boot lease is revoked by the node cleanup.
		s.verify(t, "", created, nil)
		report["released"] = rooms
		report["leases"] = 0
		for key, n := range s.counts() {
			require.Positive(t, n, key)
			report[key] = n
		}
	})
	require.True(t, ok)
	require.Eventually(t, func() bool {
		return s.mongoNet.live.Load() == 0 && s.redisNet.live.Load() == 0 && s.etcdNet.live.Load() == 0
	}, 2*time.Second, 10*time.Millisecond)
	report["drained"] = true
	signal(t, "storage.json", report)
}
