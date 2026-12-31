package guild

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
)

const (
	defaultProbeInterval  = 3 * time.Second
	defaultProbeTimeout   = 2 * time.Second
	defaultProbeFreshness = 10 * time.Second
)

// ErrDependencyUnavailable reports that the dedicated guild MongoDB dependency
// is unverified, unhealthy, or stale, rejecting unexecuted requests without
// retiring the shared Room ownership node.
var ErrDependencyUnavailable = errors.New("guild dependency unavailable")

// ProbeFunc verifies the dedicated guild MongoDB dependency within ctx.
type ProbeFunc func(ctx context.Context) error

// HealthOptions configures the bounded single-loop guild dependency monitor.
type HealthOptions struct {
	Interval  time.Duration
	Timeout   time.Duration
	Freshness time.Duration
	InitialOK bool
	Now       func() time.Time
}

type healthMonitor struct {
	probe     ProbeFunc
	interval  time.Duration
	timeout   time.Duration
	freshness time.Duration
	now       func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu             sync.Mutex
	verifiedOnce   bool
	healthyState   bool
	lastOK         time.Time
	loggedDegraded bool
}

func startHealthMonitor(probe ProbeFunc, opts HealthOptions) *healthMonitor {
	interval := opts.Interval
	if interval <= 0 {
		interval = defaultProbeInterval
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	freshness := opts.Freshness
	if freshness <= 0 {
		freshness = defaultProbeFreshness
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &healthMonitor{
		probe:     probe,
		interval:  interval,
		timeout:   timeout,
		freshness: freshness,
		now:       nowFn,
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	if probe == nil {
		close(h.done)
		return h
	}
	if opts.InitialOK {
		h.verifiedOnce = true
		h.healthyState = true
		h.lastOK = nowFn()
	}
	go h.run(opts.InitialOK)
	return h
}

func (h *healthMonitor) run(initialWait bool) {
	defer close(h.done)
	if initialWait {
		if !h.sleep(h.interval) {
			return
		}
	}
	for {
		if h.ctx.Err() != nil {
			return
		}
		h.probeOnce()
		if !h.sleep(h.interval) {
			return
		}
	}
}

func (h *healthMonitor) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-h.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (h *healthMonitor) probeOnce() {
	started := h.now()
	pctx, cancel := context.WithTimeout(h.ctx, h.timeout)
	err := h.probe(pctx)
	if err == nil {
		if perr := pctx.Err(); perr != nil {
			err = perr
		} else if h.now().Sub(started) >= h.timeout {
			err = context.DeadlineExceeded
		}
	}
	cancel()
	if h.ctx.Err() != nil {
		return
	}
	h.record(err)
}

func (h *healthMonitor) record(err error) {
	h.mu.Lock()
	if err == nil {
		wasDegraded := h.loggedDegraded
		h.verifiedOnce = true
		h.healthyState = true
		h.lastOK = h.now()
		h.loggedDegraded = false
		h.mu.Unlock()
		if wasDegraded {
			slog.Info("guild dependency recovered")
		}
		return
	}
	shouldLog := !h.loggedDegraded
	h.healthyState = false
	h.loggedDegraded = true
	h.mu.Unlock()
	if shouldLog {
		slog.Warn("guild dependency degraded", "reason", classifyProbeReason(err))
	}
}

func classifyProbeReason(err error) string {
	switch {
	case errors.Is(err, errAuthFailed):
		return "auth"
	case errors.Is(err, errCollectionFailed):
		return "collection"
	case errors.Is(err, errIndexFailed):
		return "index"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "probe_failed"
	}
}

func (h *healthMonitor) healthy() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	elapsed := h.now().Sub(h.lastOK)
	ok := h.verifiedOnce && h.healthyState && !h.lastOK.IsZero() && elapsed >= 0 && elapsed <= h.freshness
	h.mu.Unlock()
	return ok
}

func (h *healthMonitor) cancelLoop() {
	if h == nil || h.cancel == nil {
		return
	}
	h.cancel()
}

func (h *healthMonitor) wait(ctx context.Context) error {
	if h == nil || h.done == nil {
		return nil
	}
	select {
	case <-h.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NewWithProbe constructs a guild Runtime with an independent bounded
// background dependency monitor. When opts.InitialOK is false, the runtime
// stays unready until the first online probe succeeds.
func NewWithProbe(store Store, node ownership.Node, probe ProbeFunc, opts HealthOptions) *Runtime {
	r := New(store, node)
	r.health = startHealthMonitor(probe, opts)
	return r
}

func (r *Runtime) dependencyHealthy() bool {
	return r != nil && (r.health == nil || r.health.healthy())
}

// Ready reports whether the guild runtime is active, holds valid shared node
// authority, and has a fresh verified guild dependency probe.
func (r *Runtime) Ready() bool {
	return r != nil && !r.host.Stopped() && r.node != nil && r.node.Valid() && r.dependencyHealthy()
}

// ReadyHTTP serves the independent /guild-readyz readiness probe (200 ready,
// 503 degraded, stale, unverified, fenced, or stopped).
func (r *Runtime) ReadyHTTP(w http.ResponseWriter, _ *http.Request) {
	if !r.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}
