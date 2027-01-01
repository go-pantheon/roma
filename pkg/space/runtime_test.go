package space

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/activation"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
)

func TestRoomAndDirectoryAddresses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := new(memory)
	r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
	r.host = activation.New(activation.Config{
		Scope: spaceScope, Kind: "room", MaxActive: 3, ActorDepth: 1,
		ColdLimit: 64, WriteTimeout: writeTimeout, StopTimeout: stopCheckpointTimeout, IdleDelay: idleDelay,
	}, activation.Hooks[spaceData]{
		Validate: func(slot *activation.Slot[spaceData]) bool { return r.store.Valid(slot.Token) },
	})
	a := mustBind(t, r, 42)
	err := r.run(ctx, a, func() error {
		room := address{Scope: "space", Kind: "room", Key: 42}
		if err := r.host.Do(ctx, room.Key, func() error { return nil }); !errors.Is(err, actor.ErrBusy) {
			t.Fatalf("room did not occupy its ID: %v", err)
		}
		if _, err := r.Bind(ctx, 42, false); !errors.Is(err, actor.ErrBusy) {
			t.Fatalf("same room admitted: %v", err)
		}
		return r.List(ctx, 42, func() error {
			dir := address{Scope: "space", Kind: "directory", Key: 42}
			if err := r.host.DoScoped(ctx, dir.Scope, dir.Kind, dir.Key, func() error { return nil }); !errors.Is(err, actor.ErrBusy) {
				t.Fatalf("directory did not occupy its UID: %v", err)
			}
			return nil
		})
	})
	if err != nil || m.value.ID != 42 || r.host.ActiveCount() != 1 || r.host.Lookup(42) != a.slot || r.completed.Load() != 3 {
		t.Fatal(err, m.value.ID, r.host.ActiveCount(), r.completed.Load())
	}
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

type watchNode struct {
	ownership.Node
	ticks int
}

func (n *watchNode) Valid() bool {
	n.ticks++
	return true
}

func TestWatchUsesProbeWithoutCountingWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewRuntime(nil, nil)
		node := new(watchNode)
		probe := address{Scope: "space", Kind: "watchdog", Key: 1}
		err := r.host.DoScoped(ctx, probe.Scope, probe.Kind, probe.Key, func() error {
			go r.Watch(ctx, node)
			time.Sleep(2500 * time.Millisecond)
			synctest.Wait()
			if node.ticks != 1 {
				t.Fatalf("watch did not queue behind probe: %d ticks", node.ticks)
			}
			return nil
		})
		synctest.Wait()
		if err != nil || node.ticks != 2 || r.running.Load() != 0 || r.completed.Load() != 0 {
			t.Fatalf("probe error = %v, ticks = %d, running = %d, completed = %d", err, node.ticks, r.running.Load(), r.completed.Load())
		}
	})
}

func TestCheckpointAndRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := new(memory)
		faults := make(chan error, 1)
		r := NewRuntime(m, func(_ int64, err error) { faults <- err })
		binding := mustBind(t, r, 1)
		run := func(a Action, uid int64) State {
			t.Helper()
			s, err := r.Execute(t.Context(), binding, Command{ID: 1, Kind: 1, Actor: uid, Action: a}, 42)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		run(Create, 1)
		if m.value.Version != 1 {
			t.Fatal("create not durable")
		}
		run(Request, 2)
		time.Sleep(90 * time.Millisecond)
		s := run(Request, 3)
		s.Requests[0] = 99
		if m.value.Version != 1 {
			t.Fatal("no batching")
		}
		visible, err := r.Load(t.Context(), binding)
		if err != nil || visible.Requests[0] != 2 {
			t.Fatal(visible, err)
		}
		time.Sleep(11 * time.Millisecond)
		synctest.Wait()
		if m.value.Version != 2 || m.value.Requests[0] != 2 {
			t.Fatal(m.value)
		}
		run(Request, 4)
		m.Lock()
		m.fail = ownership.ErrFenced
		m.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-faults:
			if !errors.Is(err, ownership.ErrFenced) {
				t.Fatal(err)
			}
		default:
			t.Fatal("silent checkpoint failure")
		}
		if _, err = r.Load(t.Context(), binding); !errors.Is(err, ownership.ErrFenced) {
			t.Fatal("stale binding", err)
		}
		binding = mustBind(t, r, 1)
		visible, err = r.Load(t.Context(), binding)
		if err != nil || visible.Version != 2 {
			t.Fatal(visible, err)
		}
		if _, err = r.Execute(t.Context(), binding, Command{ID: 1, Actor: 1, Action: Close}, 43); !errors.Is(err, ownership.ErrFenced) || m.value.Closed {
			t.Fatal("failed close acknowledged", err)
		}
		m.fail = nil
		binding = mustBind(t, r, 1)
		run(Request, 5)
		if err := r.Stop(context.Background()); err != nil || m.value.Version != 3 {
			t.Fatal(m.value, err)
		}
	})
}

type checkpointStore struct {
	memory
	write func(context.Context) error
}

func (*checkpointStore) Valid(ownership.Token) bool                                   { return true }
func (*checkpointStore) Release(context.Context, int64, ownership.Token, int64) error { return nil }
func (s *checkpointStore) Save(ctx context.Context, _ ownership.Token, _ State) error {
	return s.write(ctx)
}

func TestStopStartsCheckpointBudgetAfterDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const drainTime = 11 * time.Second
		const budget = 10 * time.Second
		const writeTime = 1750 * time.Millisecond
		start := time.Now()
		var written int
		store := &checkpointStore{write: func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			want := min(2*time.Second, time.Until(start.Add(drainTime+budget)))
			if !ok || time.Until(deadline) != want {
				t.Errorf("write budget = %v, want %v", time.Until(deadline), want)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(writeTime):
				written++
				return nil
			}
		}}
		r := NewRuntime(store, func(int64, error) {})
		running := make(chan error, 1)
		go func() {
			running <- r.host.Do(t.Context(), 1, func() error {
				time.Sleep(drainTime)
				return nil
			})
		}()
		synctest.Wait()
		queued := make(chan error, 1)
		go func() {
			queued <- r.host.Do(t.Context(), 1, func() error {
				for id := int64(1); id <= 6; id++ {
					slot, _ := r.host.ReserveSlot(id)
					a := &Activation{slot: slot}
					slot.State.owner = a
					slot.Published.Store(true)
					r.stage(a, State{ID: id, Version: 1})
				}
				return nil
			})
		}()
		synctest.Wait()
		stopped := make(chan error, 1)
		go func() { stopped <- r.Stop(t.Context()) }()
		synctest.Wait()
		dummySlot := &activation.Slot[spaceData]{ID: 7}
		if _, err := r.Load(t.Context(), &Activation{slot: dummySlot}); !errors.Is(err, actor.ErrStopped) {
			t.Errorf("admission during drain: %v", err)
		}
		if err := <-running; err != nil {
			t.Fatal(err)
		}
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
		if err := <-stopped; !errors.Is(err, context.DeadlineExceeded) || written != 5 || time.Since(start) != drainTime+budget {
			t.Fatalf("stop error = %v, completed writes = %d, elapsed = %v", err, written, time.Since(start))
		}
	})
}

func TestStopHonorsParentCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := &checkpointStore{write: func(ctx context.Context) error {
			cancel()
			return ctx.Err()
		}}
		r := NewRuntime(store, func(int64, error) {})
		slot, _ := r.host.ReserveSlot(1)
		a := &Activation{slot: slot}
		slot.State.owner = a
		slot.Published.Store(true)
		r.stage(a, State{ID: 1, Version: 1})
		if err := r.Stop(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("stop error = %v, want canceled", err)
		}
	})
}

// Directory repair uses only confirmed identity and open/closed status.
type indexedStore struct {
	memory
	listedVersion atomic.Int64
	projects      atomic.Int64
}

func (s *indexedStore) Project(_ context.Context, _ ownership.Token, v State) {
	s.projects.Add(1)
	s.listedVersion.Store(v.Version)
	if v.Closed {
		s.listedVersion.Store(0)
	}
}

type recoveryCase struct {
	name            string
	detail, expired bool
	winner          Command
	index           int64
	requests        []int64
}

func TestPendingDirectoryRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []recoveryCase{
		{name: "retry", index: 1, requests: []int64{2}},
		{name: "detail", detail: true, index: 1, requests: []int64{2}},
		{name: "due", expired: true, index: 2, requests: []int64{2}},
		{name: "newer", winner: Command{ID: 42, Actor: 3, Action: Request}, index: 2, requests: []int64{3}},
		{name: "tombstone", winner: Command{ID: 42, Actor: 1, Action: Close}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tc.run)
		})
	}
}

func (tc recoveryCase) run(t *testing.T) {
	ctx := t.Context()
	store := new(indexedStore)
	r := NewRuntime(store, func(_ int64, err error) {
		if !errors.Is(err, ownership.ErrFenced) {
			t.Error(err)
		}
	})
	a := mustBind(t, r, 42)
	create := Command{ID: 42, Actor: 1, Kind: 2, Action: Create}
	if _, err := r.Execute(ctx, a, create, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 2, Action: Request}, 2); err != nil {
		t.Fatal(err)
	}
	if tc.expired {
		a.slot.State.deadline = time.Now()
	}
	if tc.winner.Action != 0 {
		// A different owner has taken over. Never execute this retry on the winner.
		store.token = ownership.Token{}
		if _, err := r.Execute(ctx, a, create, 3); !errors.Is(err, ownership.ErrFenced) {
			t.Fatal(err)
		}
		if err := r.Stop(ctx); !errors.Is(err, ownership.ErrFenced) {
			t.Fatal(err)
		}
		r = NewRuntime(store, func(_ int64, err error) { t.Error(err) })
		a = mustBind(t, r, 42)
		if _, err := r.Execute(ctx, a, tc.winner, 3); err != nil {
			t.Fatal(err)
		}
		if a.slot.State.pending != nil {
			a.slot.State.deadline = time.Now()
		}
	}
	store.listedVersion.Store(0)
	var got State
	var err error
	if tc.detail {
		got, err = r.Load(ctx, a)
	} else {
		got, err = r.Execute(ctx, a, create, 4)
	}
	closed := tc.winner.Action == Close
	checkRecoveredRoom(t, got, err, closed, tc.index, tc.requests)
	if tc.detail {
		if store.listedVersion.Load() != 0 {
			t.Error("resident detail repaired the directory synchronously")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		tc.index = 2
	}
	if store.listedVersion.Load() != tc.index {
		t.Errorf("before drain: index = %d, want %d", store.listedVersion.Load(), tc.index)
	}
	if err := r.Stop(ctx); err != nil {
		t.Error(err)
	}
	if store.listedVersion.Load() != tc.index || store.value.Version != 2 || store.value.Closed != closed || !slices.Equal(store.value.Requests, tc.requests) {
		t.Errorf("after drain: index = %d, durable = %+v", store.listedVersion.Load(), store.value)
	}
}

func checkRecoveredRoom(t *testing.T, got State, err error, closed bool, version int64, requests []int64) {
	t.Helper()
	if closed {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("retry against tombstone: %v", err)
		}
		return
	}
	if err != nil || got.Version != version || !slices.Equal(got.Requests, requests) {
		t.Errorf("room = %+v, err = %v, want requests %v", got, err, requests)
	}
}

func TestIdleReleaseAndStaleCallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := new(memory)
		r := NewRuntime(m, func(_ int64, e error) { t.Error(e) })
		ctx := t.Context()
		first := mustBind(t, r, 42)
		if _, err := r.Execute(ctx, first, Command{ID: 42, Actor: 1, Kind: 2, Action: Create}, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(ctx, first, Command{ID: 42, Actor: 2, Action: Request}, 2); err != nil {
			t.Fatal(err)
		}
		var timer *checkpoint
		if err := r.host.Do(ctx, 42, func() error { timer = first.slot.State.pending; return nil }); err != nil {
			t.Fatal(err)
		}
		r.Unbind(first)
		time.Sleep(idleDelay - time.Second)
		synctest.Wait()
		second := mustBind(t, r, 42)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if second != first || m.releases != 0 || m.value.Version != 2 {
			t.Fatal("reconnect lost activation or checkpoint", m.value)
		}
		r.Unbind(second)
		time.Sleep(idleDelay + time.Second)
		synctest.Wait()
		if r.host.ActiveCount() != 0 || m.releases != 1 || r.Valid(first) {
			t.Fatal("idle activation retained", m.releases)
		}
		next := mustBind(t, r, 42)
		if next.Token().Epoch != 2 || next.Token().ActivationID == first.Token().ActivationID {
			t.Fatal(next.Token())
		}
		r.checkpoint(first, timer)
		if _, err := r.Execute(ctx, first, Command{ID: 42, Actor: 1, Action: Close}, 3); !errors.Is(err, ownership.ErrFenced) {
			t.Fatal(err)
		}
		s, err := r.Load(ctx, next)
		if err != nil || s.Closed || !slices.Equal(s.Requests, []int64{2}) || m.writes != 2 {
			t.Fatal(s, err, m.writes)
		}
		if err := r.Stop(ctx); err != nil || m.releases != 2 {
			t.Fatal(err, m.releases)
		}
	})
}

func TestUnknownPinsActivation(t *testing.T) {
	t.Parallel()
	for _, release := range []bool{true, false} {
		name := "save"
		if release {
			name = "release"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				checkUnknown(t, release)
			})
		})
	}
}

func checkUnknown(t *testing.T, release bool) {
	t.Helper()
	ctx := t.Context()
	m := new(memory)
	var reported error
	r := NewRuntime(m, func(_ int64, e error) { reported = e })
	a := mustBind(t, r, 1)
	if _, err := r.Execute(ctx, a, Command{ID: 1, Actor: 1, Kind: 1, Action: Create}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, a, Command{ID: 1, Actor: 2, Action: Request}, 2); err != nil {
		t.Fatal(err)
	}
	m.Lock()
	if release {
		m.releaseError = ownership.ErrUnknown
	} else {
		m.fail = ownership.ErrUnknown
	}
	m.Unlock()
	r.Unbind(a)
	time.Sleep(idleDelay + time.Second)
	synctest.Wait()
	if !errors.Is(reported, ownership.ErrUnknown) || r.Valid(a) || r.host.Lookup(1) != a.slot {
		t.Fatal("unknown operation forgotten", reported)
	}
	if _, err := r.Bind(ctx, 1, true); err == nil {
		t.Fatal("reacquired unresolved key")
	}
	if _, err := r.Load(ctx, a); !errors.Is(err, ownership.ErrFenced) {
		t.Fatal("served frozen key", err)
	}
	if err := r.Stop(ctx); !errors.Is(err, ownership.ErrUnknown) {
		t.Fatal(err)
	}
	if m.generation != 1 || m.writes != 2 || release && m.releases != 1 || !release && m.releases != 0 {
		t.Fatal(m.generation, m.writes, m.releases)
	}
}

func TestLostLeaseRejectsQueuedCloseAndDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		m := new(memory)
		r := NewRuntime(m, func(_ int64, e error) {
			if !errors.Is(e, ownership.ErrFenced) {
				t.Error(e)
			}
		})
		a := mustBind(t, r, 42)
		if _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 1, Kind: 1, Action: Create}, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 2, Action: Request}, 2); err != nil {
			t.Fatal(err)
		}
		resume := make(chan struct{})
		running := make(chan error, 1)
		go func() { running <- r.host.Do(ctx, 42, func() error { <-resume; return nil }) }()
		synctest.Wait()
		queued := make(chan error, 1)
		go func() { _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 1, Action: Close}, 3); queued <- err }()
		synctest.Wait()
		m.token = ownership.Token{}
		close(resume)
		if err := <-running; err != nil {
			t.Fatal(err)
		}
		if err := <-queued; !errors.Is(err, ownership.ErrFenced) {
			t.Fatal(err)
		}
		if err := r.Stop(ctx); !errors.Is(err, ownership.ErrFenced) {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if m.writes != 1 || m.releases != 0 || m.value.Closed || len(m.value.Requests) != 0 {
			t.Fatal(m.value, m.writes, m.releases)
		}
	})
}

func TestApproveCloseRace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := new(memory)
	r := NewRuntime(m, func(_ int64, e error) { t.Error(e) })
	a := mustBind(t, r, 1)
	for _, cmd := range []Command{{ID: 1, Actor: 1, Kind: 1, Action: Create}, {ID: 1, Actor: 2, Action: Request}} {
		if _, err := r.Execute(ctx, a, cmd, 1); err != nil {
			t.Fatal(err)
		}
	}
	approved := make(chan error, 1)
	go func() {
		_, err := r.Execute(ctx, a, Command{ID: 1, Actor: 1, Target: 2, Action: Approve}, 2)
		approved <- err
	}()
	if _, err := r.Execute(ctx, a, Command{ID: 1, Actor: 1, Action: Close}, 2); err != nil {
		t.Fatal(err)
	}
	if err := <-approved; err != nil && !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if err := r.Stop(ctx); err != nil || !m.value.Closed || len(m.value.Members)+len(m.value.Requests) != 0 {
		t.Fatal(err, m.value)
	}
	if _, state, err := m.Acquire(ctx, 1, true); !errors.Is(err, ownership.ErrClosed) || !state.Closed {
		t.Fatal(err, state)
	}
}

func BenchmarkResidentRoom(b *testing.B) {
	m := new(memory)
	r := NewRuntime(m, func(_ int64, e error) { b.Error(e) })
	a := mustBind(b, r, 1)
	ctx := b.Context()
	if _, err := r.Execute(ctx, a, Command{ID: 1, Actor: 1, Kind: 2, Action: Create}, 1); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.Load(ctx, a); err != nil {
			b.Fatal(err)
		}
	}
	if m.writes != 1 || m.generation != 1 || m.releases != 0 {
		b.Fatal(m.writes, m.generation, m.releases)
	}
	if err := r.Stop(ctx); err != nil {
		b.Fatal(err)
	}
}

func TestResidentDetailNeverProjects(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		store := new(indexedStore)
		store.value = New(42, 1, 2, 123)
		r := NewRuntime(store, func(_ int64, e error) { t.Error(e) })
		a := mustBind(t, r, 42)
		cold := store.projects.Load()
		for range 1000 {
			s, err := r.Load(ctx, a)
			if err != nil || s.ID != 42 || s.Owner != 1 {
				t.Fatal(s, err)
			}
		}
		if store.projects.Load() != cold {
			t.Fatalf("resident detail projected %d times", store.projects.Load()-cold)
		}
		if cold != 1 || store.generation != 1 || store.writes != 0 {
			t.Fatal("cold load", cold, store.generation, store.writes)
		}
		store.listedVersion.Store(0)
		time.Sleep(90 * time.Second)
		synctest.Wait()
		if store.projects.Load() != 2 || store.listedVersion.Load() != 1 {
			t.Fatal("missing repair", store.projects.Load(), store.listedVersion.Load())
		}
		if _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 1, Action: Close}, 3); err != nil {
			t.Fatal(err)
		}
		if store.projects.Load() != 3 || store.listedVersion.Load() != 0 {
			t.Fatal("close did not prune")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if store.projects.Load() != 3 {
			t.Fatal("repaired closed room")
		}
		if err := r.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestClosedDocumentReleasesSlot(t *testing.T) {
	t.Parallel()
	m := new(memory)
	r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
	a := mustBind(t, r, 72)
	m.fail = ownership.ErrClosed
	_, err := r.Execute(t.Context(), a, Command{ID: 72, Kind: 1, Actor: 17, Action: Create}, 42)
	if !errors.Is(err, ownership.ErrClosed) {
		t.Fatalf("expected a confirmed tombstone, got %v", err)
	}
	if r.Valid(a) || r.host.ActiveCount() != 0 {
		t.Fatal("confirmed tombstone still holds an activation slot")
	}
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
}
