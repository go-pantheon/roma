package space

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
)

// Make the next Load flush a due checkpoint without firing its timer.
func dueRead(t *testing.T, store Store) (*Runtime, *Activation) {
	t.Helper()
	r := NewRuntime(store, func(_ int64, err error) { t.Error(err) })
	a := mustBind(t, r, 42)
	if _, err := r.Execute(t.Context(), a, Command{ID: 42, Actor: 2, Action: Request}, 2); err != nil {
		t.Fatal(err)
	}
	a.deadline = time.Now()
	return r, a
}

func expectQueued(t *testing.T, results <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-results:
		t.Fatal("expected queued operation, got", err)
	default:
	}
}

func checkReadRefusal(t *testing.T, r *Runtime, a *Activation) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Load(ctx, a); !errors.Is(err, context.Canceled) {
		t.Fatal("already canceled read", err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := r.Load(t.Context(), a)
		result <- err
	}()
	synctest.Wait()
	select {
	case err := <-result:
		if !errors.Is(err, ErrReadBusy) || errors.Is(err, actor.ErrBusy) {
			t.Fatal("expected a distinct read refusal", err)
		}
	default:
		t.Fatal("64th read queued instead of being refused")
	}
	other := &Activation{id: 43, state: New(43, 1, 4, 1)}
	if s, err := r.Load(t.Context(), other); err != nil || s.ID != 43 {
		t.Fatal("read limit crossed activations", s, err)
	}
}

func TestReadLimitReservesWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		hold := make(chan struct{})
		resume := sync.OnceFunc(func() { close(hold) })
		defer resume()
		store := &checkpointStore{write: func(context.Context) error { <-hold; return nil }}
		store.value = New(42, 1, 4, 1)
		r, a := dueRead(t, store)
		reads := make(chan error, 64)
		read := func(ctx context.Context) {
			_, err := r.Load(ctx, a)
			reads <- err
		}
		go read(ctx)
		synctest.Wait()
		if r.running.Load() != 1 {
			t.Fatal("first read did not enter the checkpoint")
		}
		waiting, cancel := context.WithCancel(ctx)
		defer cancel()
		for range 62 {
			go read(waiting)
		}
		expectQueued(t, reads)
		checkReadRefusal(t, r, a)

		write := make(chan error, 1)
		go func() {
			_, err := r.Execute(ctx, a, Command{ID: 42, Actor: 3, Action: Request}, 3)
			write <- err
		}()
		expectQueued(t, write)
		if _, err := r.Bind(ctx, 42, false); !errors.Is(err, actor.ErrBusy) {
			t.Fatal("actor should be full at 63 reads and one write", err)
		}
		cancel()
		for range 62 {
			if err := <-reads; !errors.Is(err, context.Canceled) {
				t.Fatal("queued read", err)
			}
		}
		for range 62 {
			go read(ctx)
		}
		expectQueued(t, reads)
		resume()
		for range 63 {
			if err := <-reads; err != nil {
				t.Fatal("read after cancellation", err)
			}
		}
		if err := <-write; err != nil {
			t.Fatal(err)
		}
		s, err := r.Load(ctx, a)
		if err != nil || !slices.Equal(s.Requests, []int64{2, 3}) {
			t.Fatal(s, err)
		}
		if n := a.readers.Count(); n != 0 {
			t.Fatal("readers after drain", n)
		}
		if err := r.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReadCheckpointFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, cause := range []error{ownership.ErrUnknown, ownership.ErrFenced, actor.ErrBusy} {
			m := &memory{value: New(42, 1, 4, 1), fail: cause}
			r, a := dueRead(t, m)
			if _, err := r.Load(t.Context(), a); !errors.Is(err, cause) || errors.Is(err, ErrReadBusy) {
				t.Fatalf("checkpoint error = %v, want %v", err, cause)
			}
			if _, err := r.Load(t.Context(), a); !errors.Is(err, ownership.ErrFenced) || m.writes != 1 {
				t.Fatal("reused retired activation", err, m.writes)
			}
			if n := a.readers.Count(); n != 0 {
				t.Fatal("readers after checkpoint failure and fencing", n)
			}
		}
	})
}

func TestReadActorRejection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := NewRuntime(&memory{value: New(42, 1, 4, 1)}, func(_ int64, err error) { t.Error(err) })
	r.group = actor.New[address](1, 1)
	a := mustBind(t, r, 42)
	err := r.group.Do(ctx, roomAddress(a.id), func() error {
		_, err := r.Load(ctx, a)
		return err
	})
	if !errors.Is(err, actor.ErrBusy) || errors.Is(err, ErrReadBusy) || a.readers.Count() != 0 {
		t.Fatal("actor refusal", err, a.readers.Count())
	}
	if s, err := r.Load(ctx, a); err != nil || s.ID != 42 {
		t.Fatal(s, err)
	}
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}
