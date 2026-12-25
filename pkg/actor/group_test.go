package actor

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestSerialAdmissionAndDrain(t *testing.T) {
	t.Parallel()
	g := New[int](2, 1)
	hold, entered := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() { first <- g.Do(t.Context(), 1, func() error { close(entered); <-hold; return nil }) }()
	<-entered
	if err := g.Do(t.Context(), 1, func() error { return nil }); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if err := g.Do(t.Context(), 2, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { g.Stop(); close(done) }()
	close(hold)
	<-done
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(g.Do(t.Context(), 1, func() error { return nil }), ErrStopped) {
		t.Fatal("admitted after shutdown")
	}
}

func TestSameKey(t *testing.T) {
	t.Parallel()
	g := New[int](1, 128)
	var n int
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if err := g.Do(t.Context(), 1, func() error { n++; return nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.Do(ctx, 1, func() error { n++; return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if n != 100 || len(g.active) != 0 {
		t.Fatal(n, len(g.active))
	}
}
