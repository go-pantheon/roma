// Package admission controls new work for one boot. It never grants entity ownership.
package admission

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
)

const (
	freshness  = 4 * time.Second
	drainLimit = 30 * time.Second
)

type Status struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Inflight    int    `json:"inflight"`
	Connections int    `json:"connections"`
}

type Gate struct {
	node         ownership.Node
	mu           sync.Mutex
	status       Status
	expires      time.Time
	deadline     time.Time
	failure      error
	stopRecorded bool
	releasing    bool
	onReject     func(time.Duration)
}

func New(node ownership.Node) *Gate {
	return &Gate{node: node, status: Status{ID: node.BootID(), State: "starting"}}
}

// SetOnReject registers an optional read-only callback invoked when admission
// explicitly rejects a new request because the gate is not ready.
func (g *Gate) SetOnReject(fn func(time.Duration)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onReject = fn
}

func (g *Gate) recordReject(start time.Time) {
	g.mu.Lock()
	fn := g.onReject
	g.mu.Unlock()
	if fn != nil {
		fn(time.Since(start))
	}
}

func (g *Gate) failLocked(err error) {
	if g.failure == nil {
		g.failure = err
	} else if !errors.Is(g.failure, err) {
		g.failure = errors.Join(g.failure, err)
	}
	g.status.State = "failed"
}

func (g *Gate) updateLocked() {
	if g.failure == nil && !g.releasing && !g.node.Valid() {
		g.failLocked(ownership.ErrFenced)
	}
	switch g.status.State {
	case "ready":
		if !time.Now().Before(g.expires) {
			g.status.State = "unavailable"
		}
	case "draining":
		if !time.Now().Before(g.deadline) {
			g.failLocked(errors.New("pre-drain deadline exceeded"))
		} else if g.status.Connections == 0 && g.status.Inflight == 0 {
			g.status.State = "drained"
		}
	}
}

func (g *Gate) refresh(ok bool, started time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updateLocked()
	switch g.status.State {
	case "starting", "unavailable", "ready":
		g.expires = started.Add(freshness)
		if ok && time.Now().Before(g.expires) {
			g.status.State = "ready"
		} else {
			g.status.State = "unavailable"
		}
	}
}

func (g *Gate) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updateLocked()
	return g.status
}

func (g *Gate) Ready() bool { return g.Status().State == "ready" }

func (g *Gate) ReadyHTTP(w http.ResponseWriter, _ *http.Request) {
	if !g.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// BeginDrain leaves the boot lease, transports and checkpoint workers running.
func (g *Gate) BeginDrain() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deadline.IsZero() && g.status.State != "failed" {
		g.deadline = time.Now().Add(drainLimit)
		g.status.State = "draining"
	}
	g.updateLocked()
	return g.status
}

func (g *Gate) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updateLocked()
	return g.failure
}

func (g *Gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updateLocked()
	if g.status.State != "ready" {
		return false
	}
	g.status.Inflight++
	return true
}

func (g *Gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Inflight--
	g.updateLocked()
}

func (g *Gate) fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failLocked(err)
}

// RecordStop preserves a persistence failure even if deregistration subsequently fails.
func (g *Gate) RecordStop(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stopRecorded {
		g.stopRecorded = true
		g.failLocked(err)
	}
}

// Mark intentional release before stopping the boot. ReleaseBoot itself
// still has to confirm ownership and the final revoke.
func (g *Gate) releaseBoot() error {
	g.mu.Lock()
	g.updateLocked()
	if g.status.State != "drained" {
		g.mu.Unlock()
		return ownership.ErrFenced
	}
	g.releasing = true
	g.mu.Unlock()
	return ownership.ReleaseBoot(g.node)
}
