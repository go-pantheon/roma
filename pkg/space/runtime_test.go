package space

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
)

func TestCheckpointAndRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := new(memory)
		faults := make(chan error, 1)
		r := NewRuntime(m, func(_ int64, err error) { faults <- err })
		run := func(a Action, uid int64) State {
			t.Helper()
			s, err := r.Execute(t.Context(), Command{ID: 1, Kind: 1, Actor: uid, Action: a}, 42)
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
		visible, err := r.Load(t.Context(), 1)
		if err != nil || visible.Requests[0] != 2 {
			t.Fatal(visible, err)
		}
		time.Sleep(11 * time.Millisecond)
		synctest.Wait()
		if m.value.Version != 3 || m.value.Requests[0] != 2 {
			t.Fatal(m.value)
		}
		run(Request, 4)
		m.Lock()
		m.fail = ErrConflict
		m.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-faults:
			if !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		default:
			t.Fatal("silent checkpoint failure")
		}
		visible, err = r.Load(t.Context(), 1)
		if err != nil || visible.Version != 3 {
			t.Fatal(visible, err)
		}
		if _, err = r.Execute(t.Context(), Command{ID: 1, Actor: 1, Action: Close}, 43); !errors.Is(err, ErrConflict) || m.value.Closed {
			t.Fatal("failed close acknowledged", err)
		}
		m.fail = nil
		run(Request, 5)
		if err := r.Stop(context.Background()); err != nil || m.value.Version != 4 {
			t.Fatal(m.value, err)
		}
	})
}

type checkpointStore struct {
	memory
	write func(context.Context) error
}

func (s *checkpointStore) Commit(ctx context.Context, _ int64, _ State) error {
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
			running <- r.group.Do(t.Context(), 1, func() error {
				time.Sleep(drainTime)
				return nil
			})
		}()
		synctest.Wait()
		queued := make(chan error, 1)
		go func() {
			queued <- r.group.Do(t.Context(), 1, func() error {
				for id := int64(1); id <= 6; id++ {
					if err := r.stage(1, State{ID: id, Version: 2}); err != nil {
						return err
					}
				}
				return nil
			})
		}()
		synctest.Wait()
		stopped := make(chan error, 1)
		go func() { stopped <- r.Stop(t.Context()) }()
		synctest.Wait()
		if _, err := r.Load(t.Context(), 7); !errors.Is(err, actor.ErrStopped) {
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
		if err := r.stage(1, State{ID: 1, Version: 2}); err != nil {
			t.Fatal(err)
		}
		if err := r.Stop(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("stop error = %v, want canceled", err)
		}
	})
}

// Match the room repository: loads repair the directory, membership
// checkpoints alone do not.
type indexedStore struct {
	memory
	listedVersion int64
}

func (s *indexedStore) Load(ctx context.Context, id int64) (State, error) {
	v, err := s.memory.Load(ctx, id)
	if err == nil {
		s.listedVersion = v.Version
		if v.Closed {
			s.listedVersion = 0
		}
	}
	return v, err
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
	r := NewRuntime(store, func(_ int64, err error) { t.Error(err) })
	create := Command{ID: 42, Actor: 1, Kind: 2, Action: Create}
	if _, err := r.Execute(ctx, create, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, Command{ID: 42, Actor: 2, Action: Request}, 2); err != nil {
		t.Fatal(err)
	}
	if tc.expired {
		r.lookup(42).deadline = time.Now()
	}
	if tc.winner.Action != 0 {
		if _, err := Execute(ctx, store, tc.winner, 3); err != nil {
			t.Fatal(err)
		}
	}
	store.listedVersion = 0
	var got State
	var err error
	if tc.detail {
		got, err = r.Load(ctx, 42)
	} else {
		got, err = r.Execute(ctx, create, 4)
	}
	closed := tc.winner.Action == Close
	checkRecoveredRoom(t, got, err, closed, tc.requests)
	if store.listedVersion != tc.index {
		t.Errorf("before drain: index = %d, want %d", store.listedVersion, tc.index)
	}
	if err := r.Stop(ctx); err != nil {
		t.Error(err)
	}
	if store.listedVersion != tc.index || store.value.Version != 2 || store.value.Closed != closed || !slices.Equal(store.value.Requests, tc.requests) {
		t.Errorf("after drain: index = %d, durable = %+v", store.listedVersion, store.value)
	}
}

func checkRecoveredRoom(t *testing.T, got State, err error, closed bool, requests []int64) {
	t.Helper()
	if closed {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("retry against tombstone: %v", err)
		}
		return
	}
	if err != nil || got.Version != 2 || !slices.Equal(got.Requests, requests) {
		t.Errorf("room = %+v, err = %v, want requests %v", got, err, requests)
	}
}
