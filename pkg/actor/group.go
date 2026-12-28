// Package actor serializes work by entity. The caller owns the goroutine and
// context. Connections never own the entity or control its lifetime.
package actor

import (
	"context"
	"errors"
	"sync"
)

var (
	ErrBusy    = errors.New("entity queue full")
	ErrStopped = errors.New("entity group stopped")
)

// Address identifies a server-side queue within a scope and business kind.
// Use concrete scope and key types with stable equality, never NaNs or
// interfaces containing non-comparable values.
type Address[S, K comparable] struct {
	Scope S
	Kind  string
	Key   K
}

type Group[K comparable] struct {
	mu          sync.Mutex
	active      map[K]*queue
	keys, depth int
	stopped     bool
	workers     sync.WaitGroup
}

type queue struct {
	token chan struct{}
	refs  int
}

// New bounds both concurrent keys and admitted calls per key (including the runner).
func New[K comparable](keys, depth int) *Group[K] {
	if keys < 1 || depth < 1 {
		panic("invalid actor limits")
	}
	return &Group[K]{active: make(map[K]*queue), keys: keys, depth: depth}
}

func (g *Group[K]) admit(k K) (*queue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return nil, ErrStopped
	}
	q := g.active[k]
	if q == nil {
		if len(g.active) >= g.keys {
			return nil, ErrBusy
		}
		q = &queue{token: make(chan struct{}, 1)}
		g.active[k] = q
	}
	if q.refs >= g.depth {
		return nil, ErrBusy
	}
	q.refs++
	g.workers.Add(1)
	return q, nil
}

// Do never detaches an in-flight callback on cancellation. A handler may
// therefore safely use the request's borrowed buffers until Do returns.
func (g *Group[K]) Do(ctx context.Context, k K, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q, err := g.admit(k)
	if err != nil {
		return err
	}
	defer func() {
		g.mu.Lock()
		q.refs--
		if q.refs == 0 {
			delete(g.active, k)
		}
		g.mu.Unlock()
		g.workers.Done()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case q.token <- struct{}{}:
		defer func() { <-q.token }()
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn()
	}
}

// Stop rejects new calls and waits for all admitted work to finish.
func (g *Group[K]) Stop() {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	g.workers.Wait()
}
