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
	node     ownership.Node
	mu       sync.Mutex
	status   Status
	expires  time.Time
	deadline time.Time
	failure  error
	stopErr  error
}

func New(node ownership.Node) *Gate {
	return &Gate{node: node, status: Status{ID: node.BootID(), State: "starting"}}
}

func (g *Gate) failLocked(err error) {
	if g.failure == nil {
		g.failure = err
	}
	g.status.State = "failed"
}

func (g *Gate) updateLocked() {
	if !g.node.Valid() {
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
	return errors.Join(g.failure, g.stopErr)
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
	if g.stopErr == nil {
		g.stopErr = err
	}
	g.status.State = "failed"
}
