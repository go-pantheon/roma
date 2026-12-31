package timers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type failCompleteStore struct {
	Store
	failNext atomic.Bool
	failErr  error
}

func (f *failCompleteStore) Complete(ctx context.Context, key Key, version, ownerEpoch int64, completedAt time.Time) error {
	if f.failNext.CompareAndSwap(true, false) {
		if f.failErr != nil {
			return f.failErr
		}
		return errors.New("simulated PG complete lost")
	}
	return f.Store.Complete(ctx, key, version, ownerEpoch, completedAt)
}

func TestCancelBeforeDueAndInFlightAndDoneConflict(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := NewMemoryStore("dev/blue/pantheon", 1)
		now := time.Now().UTC()

		// 1. Cancelled before due never runs.
		t1, _, err := store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 10, Kind: "grant", TaskKey: "before-due"},
			DueAt: now.Add(time.Minute),
		})
		require.NoError(t, err)
		c1, err := store.Cancel(t.Context(), 10, "grant", "before-due", t1.Version, 0, now)
		require.NoError(t, err)
		require.Equal(t, StateCancelled, c1.State)
		require.Equal(t, int64(2), c1.Version)
		// Stale version cancel returns ErrCancelled (already cancelled) or ErrVersionMismatch.
		_, err = store.Cancel(t.Context(), 10, "grant", "before-due", t1.Version, 0, now)
		require.ErrorIs(t, err, ErrCancelled)

		// 2. Cancelled in-flight (after ClaimDueBatch, before actor execution) never runs.
		t2, _, err := store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 10, Kind: "grant", TaskKey: "in-flight"},
			DueAt: now.Add(-time.Second),
		})
		require.NoError(t, err)
		claimed, err := store.ClaimDueBatch(t.Context(), now, 30*time.Second, 4)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		require.Equal(t, "in-flight", claimed[0].TaskKey)

		c2, err := store.Cancel(t.Context(), 10, "grant", "in-flight", t2.Version, 1, now)
		require.NoError(t, err)
		require.Equal(t, StateCancelled, c2.State)
		require.Nil(t, c2.LeaseUntil)

		// ExecuteTask must skip cancelled task with zero mutation and zero saves.
		states := map[int64]*testPlayerState{10: {seen: make(map[string]bool)}}
		var ran atomic.Bool
		reg := NewRegistry()
		reg.Register("grant", func(ctx life.Context, _ Task) (Outcome, error) {
			ran.Store(true)
			ctx.Changed()
			return Complete(), nil
		})
		node := new(testNode)
		mgr, stop, persisters := newTestManager(t, node, 1, states)
		defer func() { require.NoError(t, stop()) }()
		svcCtx := t.Context()
		err = mgr.Execute(svcCtx, 10, nil, func(c life.Context) error {
			return ExecuteTask(c, store, reg, claimed[0])
		})
		require.NoError(t, err)
		require.False(t, ran.Load())
		require.Zero(t, persisters[10].saves.Load())

		// 3. Soft-state rows preserved (never deleted); done task refuses Cancel with ErrConflict.
		t3, _, err := store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 10, Kind: "grant", TaskKey: "already-done"},
			DueAt: now.Add(-time.Second),
		})
		require.NoError(t, err)
		require.NoError(t, store.Complete(t.Context(), t3.Key, t3.Version, 1, now))
		_, err = store.Cancel(t.Context(), 10, "grant", "already-done", t3.Version+1, 1, now)
		require.ErrorIs(t, err, ErrConflict)
		require.Equal(t, 3, store.Count())
	})
}

func TestScheduleIdempotencyAndPayloadConflict(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore("dev/blue/pantheon", 1)
	due := time.Now().UTC().Add(time.Minute)
	key := Key{Scope: store.Scope(), SID: 1, UID: 22, Kind: "grant", TaskKey: "idem-1"}

	first, created, err := store.Schedule(t.Context(), Task{Key: key, DueAt: due, Payload: json.RawMessage(`{"b":2,"a":1}`)})
	require.NoError(t, err)
	require.True(t, created)

	// Reordered JSON keys canonicalize identically -> idempotent.
	dup, created, err := store.Schedule(t.Context(), Task{Key: key, DueAt: due.Add(time.Hour), Payload: json.RawMessage(`{"a": 1, "b": 2}`)})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.Version, dup.Version)

	// Different payload -> ErrConflict.
	_, _, err = store.Schedule(t.Context(), Task{Key: key, DueAt: due, Payload: json.RawMessage(`{"a":1,"b":3}`)})
	require.ErrorIs(t, err, ErrConflict)

	// Non-object JSON -> ErrInvalid.
	_, _, err = store.Schedule(t.Context(), Task{Key: key, DueAt: due, Payload: json.RawMessage(`[1,2]`)})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestOwnerEpochFencingAndCrashFailoverExactlyOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		base := NewMemoryStore("dev/blue/pantheon", 1)
		store := &failCompleteStore{Store: base}
		now := time.Now().UTC()

		key := Key{Scope: base.Scope(), SID: 1, UID: 77, Kind: "grant", TaskKey: "failover-1"}
		_, _, err := base.Schedule(t.Context(), Task{Key: key, DueAt: now.Add(-time.Second)})
		require.NoError(t, err)

		// Shared persisted player state simulating MongoDB survival across owner crash.
		shared := map[int64]*testPlayerState{77: {seen: make(map[string]bool)}}
		var mu sync.Mutex
		var invocations int
		reg := NewRegistry()
		reg.Register("grant", func(ctx life.Context, task Task) (Outcome, error) {
			mu.Lock()
			invocations++
			mu.Unlock()
			st := ctx.UnsafeObject().(*testPlayerState)
			st.mu.Lock()
			if !st.seen[task.TaskKey] {
				st.seen[task.TaskKey] = true
				st.counter += 500
			}
			st.mu.Unlock()
			ctx.Changed()
			return Complete(), nil
		})

		// Owner 1 (Epoch=1): Checkpoint succeeds (counter=500), PG Complete fails (simulated crash).
		store.failNext.Store(true)
		node1 := new(testNode)
		mgr1, stop1, p1 := newTestManager(t, node1, 1, shared)
		defer func() { require.NoError(t, stop1()) }()
		runner1 := NewRunner(store, mgr1, node1, reg, RunnerConfig{LeaseDuration: 5 * time.Second}, slog.Default())
		handled, err := runner1.RunOnce(t.Context())
		require.Error(t, err)
		require.Zero(t, handled)
		require.Equal(t, int64(1), p1[77].saves.Load())
		require.Equal(t, int64(500), shared[77].counter)

		mid, err := base.Get(t.Context(), 77, "grant", "failover-1")
		require.NoError(t, err)
		require.Equal(t, StatePending, mid.State)
		require.Equal(t, int64(1), mid.OwnerEpoch)

		// Before lease expires, task cannot be claimed.
		early, err := base.ClaimDueBatch(t.Context(), now, 5*time.Second, 8)
		require.NoError(t, err)
		require.Empty(t, early)

		// Advance past lease expiry -> Owner 2 (Epoch=2) takes over, re-runs idempotently, completes PG.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		node2 := new(testNode)
		mgr2, stop2, _ := newTestManager(t, node2, 2, shared)
		defer func() { require.NoError(t, stop2()) }()
		runner2 := NewRunner(base, mgr2, node2, reg, RunnerConfig{LeaseDuration: 5 * time.Second}, slog.Default())
		handled, err = runner2.RunOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, handled)
		require.Equal(t, int64(500), shared[77].counter) // exactly once!
		require.Equal(t, 2, invocations)

		doneRow, err := base.Get(t.Context(), 77, "grant", "failover-1")
		require.NoError(t, err)
		require.Equal(t, StateDone, doneRow.State)
		require.Equal(t, int64(2), doneRow.OwnerEpoch)

		// Stale Owner 1 (Epoch=1) late writes are ALL fenced out.
		require.ErrorIs(t, base.Complete(t.Context(), key, mid.Version, 1, time.Now().UTC()), ownership.ErrFenced)
		require.ErrorIs(t, base.Reschedule(t.Context(), key, mid.Version, 1, time.Now().UTC().Add(time.Minute), time.Now().UTC()), ownership.ErrFenced)
		_, err = base.Cancel(t.Context(), 77, "grant", "failover-1", mid.Version, 1, time.Now().UTC())
		require.ErrorIs(t, err, ownership.ErrFenced)
	})
}

func TestStaleOwnerExecuteTaskRejectedBeforeHandler(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := NewMemoryStore("dev/blue/pantheon", 1)
		now := time.Now().UTC()
		key := Key{Scope: store.Scope(), SID: 1, UID: 88, Kind: "grant", TaskKey: "stale-exec"}
		tRow, _, err := store.Schedule(t.Context(), Task{Key: key, DueAt: now.Add(-time.Second), OwnerEpoch: 2})
		require.NoError(t, err)

		var ran atomic.Bool
		reg := NewRegistry()
		reg.Register("grant", func(life.Context, Task) (Outcome, error) {
			ran.Store(true)
			return Complete(), nil
		})
		states := map[int64]*testPlayerState{88: {seen: make(map[string]bool)}}
		node := new(testNode)
		mgr, stop, _ := newTestManager(t, node, 1, states) // stale Epoch=1
		defer func() { require.NoError(t, stop()) }()

		err = mgr.Execute(t.Context(), 88, nil, func(c life.Context) error {
			return ExecuteTask(c, store, reg, tRow)
		})
		require.ErrorIs(t, err, ownership.ErrFenced)
		require.False(t, ran.Load())
	})
}
