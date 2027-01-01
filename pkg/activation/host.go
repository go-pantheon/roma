// Package activation provides a minimal generic single-key activation host and
// read backpressure gate shared by co-located entity runtimes (room spaces and
// guilds). Domain persistence, checkpoints, directory repair, and dependency
// health probes remain in each domain via Hooks.
package activation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
)

// Config bounds a Host's actor group, cold-load concurrency, and timeouts.
type Config struct {
	Scope        string
	Kind         string
	MaxActive    int
	ActorDepth   int
	ColdLimit    int
	WriteTimeout time.Duration
	StopTimeout  time.Duration
	IdleDelay    time.Duration
}

func (c *Config) applyDefaults() {
	if c.MaxActive <= 0 {
		c.MaxActive = 4096
	}
	if c.ActorDepth <= 0 {
		c.ActorDepth = 64
	}
	if c.ColdLimit <= 0 {
		c.ColdLimit = 64
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 2 * time.Second
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = 10 * time.Second
	}
	if c.IdleDelay <= 0 {
		c.IdleDelay = 30 * time.Second
	}
}

// ReadGate enforces bounded concurrent read admission (rd1) leaving at least
// one actor queue slot reserved for writes and lifecycle operations.
type ReadGate struct {
	readers atomic.Int32
}

// Admit atomically reserves one read slot if active readers are below limit.
func (g *ReadGate) Admit(limit int32) bool {
	for {
		n := g.readers.Load()
		if n >= limit {
			return false
		}
		if g.readers.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// Release releases one previously admitted read slot.
func (g *ReadGate) Release() {
	g.readers.Add(-1)
}

// Count returns the current number of admitted readers.
func (g *ReadGate) Count() int32 {
	return g.readers.Load()
}

// Load returns the current number of admitted readers.
func (g *ReadGate) Load() int32 {
	return g.readers.Load()
}

// Store sets the admitted reader count (intended for white-box tests).
func (g *ReadGate) Store(v int32) {
	g.readers.Store(v)
}

// Slot holds the concurrency, lifecycle, and ownership state for one entity key.
type Slot[S any] struct {
	ID        int64
	Token     ownership.Token
	Window    ownership.Window
	Published atomic.Bool
	Retired   atomic.Bool
	ReadGate
	Refs  int
	idle  *time.Timer
	State S
}

func (s *Slot[S]) cancelIdleLocked() {
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
}

// Hooks connects a generic Host to a domain's ownership persistence and cleanup.
type Hooks[S any] struct {
	Validate    func(slot *Slot[S]) bool
	Release     func(ctx context.Context, slot *Slot[S]) error
	OnRetire    func(slot *Slot[S], err error)
	OnIdleError func(id int64, err error)
	OnStopError func(id int64, err error)
}

type address = actor.Address[string, int64]

// Host coordinates single-key actor serialization, cold-load admission, slot
// capacity reservation, idle unload timers, unknown-outcome pinning, and stop
// draining for one entity domain.
type Host[S any] struct {
	cfg     Config
	hooks   Hooks[S]
	group   *actor.Group[address]
	cold    chan struct{}
	stopped atomic.Bool

	mu     sync.Mutex
	active map[int64]*Slot[S]
}

// New constructs a Host with validated defaults and domain hooks.
func New[S any](cfg Config, hooks Hooks[S]) *Host[S] {
	cfg.applyDefaults()
	return &Host[S]{
		cfg:    cfg,
		hooks:  hooks,
		group:  actor.New[address](cfg.MaxActive, cfg.ActorDepth),
		cold:   make(chan struct{}, cfg.ColdLimit),
		active: make(map[int64]*Slot[S]),
	}
}

func (h *Host[S]) addr(id int64) address {
	return address{Scope: h.cfg.Scope, Kind: h.cfg.Kind, Key: id}
}

// MaxReaders returns the rd1 concurrent read ceiling (ActorDepth - 1).
func (h *Host[S]) MaxReaders() int32 {
	return int32(h.cfg.ActorDepth - 1)
}

// WriteTimeout returns the bounded per-slot persistence timeout.
func (h *Host[S]) WriteTimeout() time.Duration {
	return h.cfg.WriteTimeout
}

// Stopped reports whether admission has been closed by Stop.
func (h *Host[S]) Stopped() bool {
	return h.stopped.Load()
}

// Do runs fn serialized under the actor queue for id.
func (h *Host[S]) Do(ctx context.Context, id int64, fn func() error) error {
	return h.group.Do(ctx, h.addr(id), fn)
}

// DoScoped runs fn serialized under an arbitrary (scope, kind, key) address
// sharing this Host's actor group and Stop drain admission.
func (h *Host[S]) DoScoped(ctx context.Context, scope, kind string, key int64, fn func() error) error {
	return h.group.Do(ctx, address{Scope: scope, Kind: kind, Key: key}, fn)
}

// ActiveCount returns the current number of resident (including pinned) slots.
func (h *Host[S]) ActiveCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.active)
}

// ColdLen returns the current number of in-flight cold loads.
func (h *Host[S]) ColdLen() int {
	return len(h.cold)
}

// StopGroup closes actor group admission without yet unloading active slots.
func (h *Host[S]) StopGroup() {
	h.group.Stop()
}

// SlotState returns the current ref count and idle timer pointer for slot.
func (h *Host[S]) SlotState(slot *Slot[S]) (refs int, idle *time.Timer) {
	if slot == nil {
		return 0, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return slot.Refs, slot.idle
}

// Lookup returns the current slot pointer for id (or nil).
func (h *Host[S]) Lookup(id int64) *Slot[S] {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active[id]
}

// ActiveIDs returns a snapshot of currently resident entity IDs.
func (h *Host[S]) ActiveIDs() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]int64, 0, len(h.active))
	for id := range h.active {
		ids = append(ids, id)
	}
	return ids
}

// Valid reports whether slot is published, unretired, and valid per Hooks.Validate.
func (h *Host[S]) Valid(slot *Slot[S]) bool {
	if slot == nil || !slot.Published.Load() || slot.Retired.Load() {
		return false
	}
	if h.hooks.Validate != nil && !h.hooks.Validate(slot) {
		return false
	}
	return true
}

// TryAcquireCold reserves one cold-load slot non-blockingly.
func (h *Host[S]) TryAcquireCold() bool {
	select {
	case h.cold <- struct{}{}:
		return true
	default:
		return false
	}
}

// ReleaseCold frees a previously acquired cold-load slot.
func (h *Host[S]) ReleaseCold() {
	<-h.cold
}

// ReserveSlot creates and registers an unpublished slot for id if capacity permits.
func (h *Host[S]) ReserveSlot(id int64) (*Slot[S], bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.active) >= h.cfg.MaxActive {
		return nil, false
	}
	slot := &Slot[S]{ID: id}
	h.active[id] = slot
	return slot, true
}

// DeleteSlot removes slot if it is still the registered entry for slot.ID.
func (h *Host[S]) DeleteSlot(slot *Slot[S]) {
	h.mu.Lock()
	if h.active[slot.ID] == slot {
		delete(h.active, slot.ID)
	}
	h.mu.Unlock()
}

// PinRetired marks slot retired without deleting it from the active map so
// ambiguous/unknown outcomes prevent blind re-acquisition on this boot.
func (h *Host[S]) PinRetired(slot *Slot[S]) {
	slot.Retired.Store(true)
	h.mu.Lock()
	slot.cancelIdleLocked()
	h.mu.Unlock()
}

// Attach increments slot.Refs and cancels any pending idle unload timer.
func (h *Host[S]) Attach(slot *Slot[S]) {
	h.mu.Lock()
	defer h.mu.Unlock()
	slot.cancelIdleLocked()
	slot.Refs++
}

// Unbind decrements slot.Refs and schedules idle unload when the final ref detaches.
func (h *Host[S]) Unbind(slot *Slot[S]) {
	h.mu.Lock()
	defer h.mu.Unlock()
	slot.Refs--
	if slot.Refs == 0 && !slot.Retired.Load() && !h.stopped.Load() {
		h.startIdleLocked(slot)
	}
}

// StartIdle schedules idle unload for a slot with no attached refs.
func (h *Host[S]) StartIdle(slot *Slot[S]) {
	h.mu.Lock()
	h.startIdleLocked(slot)
	h.mu.Unlock()
}

func (h *Host[S]) startIdleLocked(slot *Slot[S]) {
	slot.cancelIdleLocked()
	var timer *time.Timer
	timer = time.AfterFunc(h.cfg.IdleDelay, func() {
		entered := false
		err := h.group.Do(context.Background(), h.addr(slot.ID), func() error {
			entered = true
			h.mu.Lock()
			current := slot.idle == timer && slot.Refs == 0 && h.active[slot.ID] == slot
			h.mu.Unlock()
			if !current {
				return nil
			}
			return h.Unload(context.Background(), slot)
		})
		if err == nil || (!entered && errors.Is(err, actor.ErrStopped)) {
			return
		}
		if entered || !errors.Is(err, actor.ErrBusy) {
			if h.hooks.OnIdleError != nil {
				h.hooks.OnIdleError(slot.ID, err)
			}
			return
		}
		h.mu.Lock()
		if slot.idle == timer && slot.Refs == 0 && !h.stopped.Load() {
			timer.Reset(time.Second)
		}
		h.mu.Unlock()
	})
	slot.idle = timer
}

// Retire marks slot retired, invokes OnRetire, cancels idle timer, and evicts
// the slot only when err is nil, ErrFenced, or ErrClosed (unknown errors stay pinned).
func (h *Host[S]) Retire(slot *Slot[S], err error) error {
	slot.Retired.Store(true)
	if h.hooks.OnRetire != nil {
		h.hooks.OnRetire(slot, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	slot.cancelIdleLocked()
	resolved := err == nil || errors.Is(err, ownership.ErrFenced) || errors.Is(err, ownership.ErrClosed)
	if resolved && h.active[slot.ID] == slot {
		delete(h.active, slot.ID)
	}
	return err
}

// Unload releases a valid resident slot using Hooks.Release and retires it.
func (h *Host[S]) Unload(ctx context.Context, slot *Slot[S]) error {
	if slot.Retired.Load() {
		return ownership.ErrUnknown
	}
	if !h.Valid(slot) {
		return h.Retire(slot, ownership.ErrFenced)
	}
	var err error
	if h.hooks.Release != nil {
		relCtx, cancel := context.WithTimeout(ctx, h.cfg.WriteTimeout)
		err = h.hooks.Release(relCtx, slot)
		cancel()
	}
	return h.Retire(slot, err)
}

// Stop closes admission, stops the actor group, and unloads every active slot
// within the configured StopTimeout budget.
func (h *Host[S]) Stop(ctx context.Context) error {
	h.stopped.Store(true)
	h.group.Stop()
	stopCtx, cancel := context.WithTimeout(ctx, h.cfg.StopTimeout)
	defer cancel()

	h.mu.Lock()
	pending := make([]*Slot[S], 0, len(h.active))
	for _, slot := range h.active {
		slot.cancelIdleLocked()
		pending = append(pending, slot)
	}
	h.mu.Unlock()

	var result error
	for _, slot := range pending {
		if err := h.Unload(stopCtx, slot); err != nil {
			if h.hooks.OnStopError != nil {
				h.hooks.OnStopError(slot.ID, err)
			}
			result = errors.Join(result, err)
		}
	}
	return result
}
