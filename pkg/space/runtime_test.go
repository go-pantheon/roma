package space

import (
	"context"
	"errors"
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
