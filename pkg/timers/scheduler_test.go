package timers

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type testNode struct {
	retired atomic.Bool
}

func (n *testNode) Valid() bool                                 { return !n.retired.Load() }
func (n *testNode) Retire()                                     { n.retired.Store(true) }
func (*testNode) BootID() string                                { return "boot-test" }
func (n *testNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type testPlayerState struct {
	mu      sync.Mutex
	counter int64
	seen    map[string]bool
}

type testPersister struct {
	id    int64
	epoch int64
	state *testPlayerState
	saves atomic.Int64
}

func (p *testPersister) ID() int64 { return p.id }
func (p *testPersister) Token() ownership.Token {
	return ownership.Token{Epoch: p.epoch, BootID: "boot", ActivationID: "act"}
}
func (p *testPersister) Valid() bool       { return true }
func (p *testPersister) UnsafeObject() any { return p.state }
func (p *testPersister) Save(context.Context) error {
	p.saves.Add(1)
	return nil
}
func (p *testPersister) Release(context.Context) error { return nil }

func newTestManager(t *testing.T, node ownership.Node, epoch int64, states map[int64]*testPlayerState) (*life.Manager, func() error, map[int64]*testPersister) {
	t.Helper()
	var mu sync.Mutex
	persisters := make(map[int64]*testPersister)
	m, stop := life.NewManager(slog.Default(), node, life.NewContext, func(_ context.Context, id int64, _ bool) (life.Persistent, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		st := states[id]
		if st == nil {
			st = &testPlayerState{seen: make(map[string]bool)}
			states[id] = st
		}
		p := &testPersister{id: id, epoch: epoch, state: st}
		persisters[id] = p
		return p, false, nil
	})
	return m, stop, persisters
}

func TestOnlineNextDueTimerFiresWithoutPolling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := NewMemoryStore("dev/blue/pantheon", 1)
		base := time.Now().UTC()

		_, created, err := store.Schedule(t.Context(), Task{
			Key:     Key{Scope: store.Scope(), SID: 1, UID: 17, Kind: "remind", TaskKey: "k-3h"},
			DueAt:   base.Add(3 * time.Hour),
			Payload: json.RawMessage(`{"n":1}`),
		})
		require.NoError(t, err)
		require.True(t, created)
		_, created, err = store.Schedule(t.Context(), Task{
			Key:     Key{Scope: store.Scope(), SID: 1, UID: 17, Kind: "remind", TaskKey: "k-24h"},
			DueAt:   base.Add(24 * time.Hour),
			Payload: json.RawMessage(`{"n":2}`),
		})
		require.NoError(t, err)
		require.True(t, created)

		var fired []string
		var firedAt []time.Duration
		reg := NewRegistry()
		reg.Register("remind", func(ctx life.Context, task Task) (Outcome, error) {
			fired = append(fired, task.TaskKey)
			firedAt = append(firedAt, time.Since(base))
			ctx.Changed()
			return Complete(), nil
		})

		node := new(testNode)
		states := make(map[int64]*testPlayerState)
		mgr, stop, _ := newTestManager(t, node, 1, states)
		defer func() { require.NoError(t, stop()) }()

		driver := NewPlayerDriver(store, reg, slog.Default())
		gateCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1")
		session, err := mgr.Connect(gateCtx, 17, nil)
		require.NoError(t, err)

		var detach func()
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			detach = driver.Attach(c)
			return nil
		}))
		defer detach()

		time.Sleep(24 * time.Hour)
		synctest.Wait()

		require.Equal(t, []string{"k-3h", "k-24h"}, fired)
		require.Equal(t, []time.Duration{3 * time.Hour, 24 * time.Hour}, firedAt)

		for _, key := range []string{"k-3h", "k-24h"} {
			got, err := store.Get(t.Context(), 17, "remind", key)
			require.NoError(t, err)
			require.Equal(t, StateDone, got.State)
			require.NotNil(t, got.CompletedAt)
		}

		// Schedule a new task while online and notify -> wakes immediately at due_at.
		_, _, err = store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 17, Kind: "remind", TaskKey: "k-25h"},
			DueAt: time.Now().UTC().Add(10 * time.Minute),
		})
		require.NoError(t, err)
		driver.Notify(17)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, []string{"k-3h", "k-24h", "k-25h"}, fired)

		session.Close()
		detach()
	})
}

func TestPlayerDriverReattachCancelsPreviousWithoutDeadlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := NewMemoryStore("dev/blue/pantheon", 1)
		reg := NewRegistry()
		fired := 0
		reg.Register("remind", func(_ life.Context, _ Task) (Outcome, error) {
			fired++
			return Complete(), nil
		})
		_, _, err := store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 19, Kind: "remind", TaskKey: "once"},
			DueAt: time.Now().UTC().Add(time.Minute),
		})
		require.NoError(t, err)

		node := new(testNode)
		states := make(map[int64]*testPlayerState)
		mgr, stop, _ := newTestManager(t, node, 1, states)
		defer func() { require.NoError(t, stop()) }()

		driver := NewPlayerDriver(store, reg, slog.Default())
		gateCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "19", xcontext.CtxOID, "19", xcontext.CtxSID, "1")
		session, err := mgr.Connect(gateCtx, 19, nil)
		require.NoError(t, err)

		var detach1, detach2 func()
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			detach1 = driver.Attach(c)
			detach2 = driver.Attach(c)
			return nil
		}))

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Equal(t, 1, fired)

		detach1()
		detach2()
		session.Close()
	})
}

func TestOfflineRunnerWakesEntityAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := NewMemoryStore("dev/blue/pantheon", 1)
		due := time.Now().UTC().Add(-time.Second)

		_, _, err := store.Schedule(t.Context(), Task{
			Key:   Key{Scope: store.Scope(), SID: 1, UID: 42, Kind: "grant", TaskKey: "t1"},
			DueAt: due,
		})
		require.NoError(t, err)

		// Simulated restart: store persists, new Manager/Runner starts fresh.
		states := map[int64]*testPlayerState{42: {seen: make(map[string]bool)}}
		reg := NewRegistry()
		reg.Register("grant", func(ctx life.Context, task Task) (Outcome, error) {
			st := ctx.UnsafeObject().(*testPlayerState)
			st.mu.Lock()
			if !st.seen[task.TaskKey] {
				st.seen[task.TaskKey] = true
				st.counter += 100
			}
			st.mu.Unlock()
			ctx.Changed()
			return Complete(), nil
		})

		node := new(testNode)
		mgr, stop, persisters := newTestManager(t, node, 1, states)
		defer func() { require.NoError(t, stop()) }()

		runner := NewRunner(store, mgr, node, reg, RunnerConfig{BatchSize: 8, Concurrency: 2}, slog.Default())
		handled, err := runner.RunOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, handled)
		require.Equal(t, int64(100), states[42].counter)
		require.Equal(t, int64(1), persisters[42].saves.Load())

		got, err := store.Get(t.Context(), 42, "grant", "t1")
		require.NoError(t, err)
		require.Equal(t, StateDone, got.State)
		require.Equal(t, int64(1), got.OwnerEpoch)
	})
}
