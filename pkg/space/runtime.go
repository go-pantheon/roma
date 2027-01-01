package space

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/roma/pkg/activation"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
)

const (
	checkpointDelay       = 100 * time.Millisecond
	stopCheckpointTimeout = 10 * time.Second
	writeTimeout          = 2 * time.Second
	idleDelay             = 30 * time.Second
	maxActive             = 4096
	actorDepth            = 64
	spaceScope            = "space"
)

type address = actor.Address[string, int64]

func roomAddress(id int64) address {
	return address{Scope: spaceScope, Kind: "room", Key: id}
}

// ErrReadBusy means a detail read was refused before entering the actor.
var ErrReadBusy = errors.New("room read limit reached")

// Acquire returns the post-acquisition image. Version always denotes the last
// confirmed write, including zero on a reservation awaiting a valid Create.
type Store interface {
	Acquire(context.Context, int64, bool) (ownership.Token, State, error)
	Valid(ownership.Token) bool
	Save(context.Context, ownership.Token, State) error
	Release(context.Context, int64, ownership.Token, int64) error
	Project(context.Context, ownership.Token, State)
}

type spaceData struct {
	owner    *Activation
	state    State
	pending  *checkpoint
	deadline time.Time
	repair   *time.Timer
}

func (d *spaceData) cancelCheckpoint() {
	if d.pending != nil {
		d.pending.timer.Stop()
		d.pending.cancel()
		d.pending = nil
	}
}

// Activation represents a resident room space backed by activation.Host.
type Activation struct {
	slot   *activation.Slot[spaceData]
	Window ownership.Window
}

// Token returns the ownership token associated with this room activation.
func (a *Activation) Token() ownership.Token {
	if a == nil || a.slot == nil {
		return ownership.Token{}
	}
	return a.slot.Token
}

// Runtime manages single-key room activations via the shared activation.Host.
type Runtime struct {
	store     Store
	host      *activation.Host[spaceData]
	report    func(int64, error)
	running   atomic.Int64
	completed atomic.Uint64
}

func NewRuntime(store Store, report func(int64, error)) *Runtime {
	r := &Runtime{
		store:  store,
		report: report,
	}
	r.host = activation.New(activation.Config{
		Scope:        spaceScope,
		Kind:         "room",
		MaxActive:    maxActive,
		ActorDepth:   actorDepth,
		ColdLimit:    64,
		WriteTimeout: writeTimeout,
		StopTimeout:  stopCheckpointTimeout,
		IdleDelay:    idleDelay,
	}, activation.Hooks[spaceData]{
		Validate: func(slot *activation.Slot[spaceData]) bool {
			return r.store.Valid(slot.Token)
		},
		OnRetire: func(slot *activation.Slot[spaceData], _ error) {
			if slot.State.repair != nil {
				slot.State.repair.Stop()
				slot.State.repair = nil
			}
			slot.State.cancelCheckpoint()
		},
		Release: func(ctx context.Context, slot *activation.Slot[spaceData]) error {
			if slot.State.pending != nil {
				if err := r.commit(ctx, slot.State.owner, slot.State.state); err != nil {
					return err
				}
			}
			relCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			defer cancel()
			return r.store.Release(relCtx, slot.ID, slot.Token, slot.State.state.Version)
		},
		OnIdleError: func(id int64, err error) {
			r.report(id, err)
		},
		OnStopError: func(id int64, err error) {
			r.report(id, err)
		},
	})
	return r
}

func (s State) clone() State {
	s.Members = slices.Clone(s.Members)
	s.Invitees = slices.Clone(s.Invitees)
	s.Requests = slices.Clone(s.Requests)
	return s
}

func (s State) projectDetail(uid int64) State {
	if uid != s.Owner {
		s.Invitees = nil
		s.Requests = nil
	}
	if !s.Has(uid) {
		s.Members = nil
	}
	return s
}

func (r *Runtime) Valid(a *Activation) bool {
	return a != nil && r.host.Valid(a.slot)
}

func (r *Runtime) Bind(ctx context.Context, id int64, create bool) (*Activation, error) {
	if id <= 0 {
		return nil, ErrInvalid
	}
	var a *Activation
	err := r.do(ctx, id, func() error {
		if slot := r.host.Lookup(id); slot != nil {
			if slot.Retired.Load() {
				return ownership.ErrUnknown
			}
			a = slot.State.owner
		} else {
			var err error
			a, err = r.acquire(ctx, id, create)
			if err != nil {
				return err
			}
		}
		if !r.Valid(a) {
			return ownership.ErrFenced
		}
		r.host.Attach(a.slot)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *Runtime) acquire(ctx context.Context, id int64, create bool) (*Activation, error) {
	if !r.host.TryAcquireCold() {
		return nil, actor.ErrBusy
	}
	defer r.host.ReleaseCold()

	slot, ok := r.host.ReserveSlot(id)
	if !ok {
		return nil, actor.ErrBusy
	}
	a := &Activation{slot: slot}
	slot.State.owner = a
	slot.Published.Store(true)

	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	t, s, err := r.store.Acquire(writeCtx, id, create)
	if err != nil {
		if errors.Is(err, ownership.ErrUnknown) {
			r.host.PinRetired(slot)
		} else {
			r.host.DeleteSlot(slot)
		}
		return nil, err
	}
	slot.Token = t
	slot.State.state = s
	if s.ID != id || s.Version < 0 || s.Closed || !r.Valid(a) {
		return nil, r.host.Retire(slot, ownership.ErrFenced)
	}
	if s.Version > 0 {
		r.project(writeCtx, a)
	}
	if err := writeCtx.Err(); err != nil {
		r.host.StartIdle(slot)
		return nil, err
	}
	return a, nil
}

func (r *Runtime) Unbind(a *Activation) {
	r.host.Unbind(a.slot)
}

func (r *Runtime) commit(ctx context.Context, a *Activation, next State) error {
	a.slot.State.cancelCheckpoint()
	if !r.Valid(a) {
		return r.host.Retire(a.slot, ownership.ErrFenced)
	}
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := r.store.Save(writeCtx, a.slot.Token, next); err != nil {
		return r.host.Retire(a.slot, err)
	}
	if !r.Valid(a) {
		return r.host.Retire(a.slot, ownership.ErrFenced)
	}
	next.Version++
	a.slot.State.state = next
	return nil
}

func (r *Runtime) stage(a *Activation, s State) {
	a.slot.State.state = s
	if a.slot.State.pending != nil {
		return
	}
	a.slot.State.deadline = time.Now().Add(checkpointDelay)
	pending := new(checkpoint)
	pending.wake, pending.cancel = context.WithCancel(context.Background())
	a.slot.State.pending = pending
	pending.timer = time.AfterFunc(checkpointDelay, func() { r.checkpoint(a, pending) })
}

type checkpoint struct {
	timer  *time.Timer
	wake   context.Context
	cancel context.CancelFunc
}

func (r *Runtime) checkpoint(a *Activation, p *checkpoint) {
	for {
		entered := false
		err := r.do(p.wake, a.slot.ID, func() error {
			entered = true
			if a.slot.State.pending != p {
				return nil
			}
			return r.commit(context.Background(), a, a.slot.State.state)
		})
		if err == nil {
			return
		}
		if !entered && (errors.Is(err, actor.ErrStopped) || errors.Is(err, p.wake.Err())) {
			return
		}
		if entered || !errors.Is(err, actor.ErrBusy) {
			r.report(a.slot.ID, err)
			return
		}
		if a.slot.Retired.Load() {
			return
		}
		select {
		case <-p.wake.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (r *Runtime) run(ctx context.Context, a *Activation, fn func() error) error {
	if a == nil || a.slot == nil {
		return ownership.ErrFenced
	}
	return r.do(ctx, a.slot.ID, func() error {
		if !r.Valid(a) {
			return ownership.ErrFenced
		}
		if a.slot.State.pending != nil && !time.Now().Before(a.slot.State.deadline) {
			if err := r.commit(context.Background(), a, a.slot.State.state); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if !r.Valid(a) && err == nil {
			return ownership.ErrFenced
		}
		return err
	})
}

func (r *Runtime) project(ctx context.Context, a *Activation) {
	if !r.Valid(a) || a.slot.State.state.Version == 0 {
		return
	}
	r.store.Project(ctx, a.slot.Token, State{ID: a.slot.ID, Version: a.slot.State.state.Version, Closed: a.slot.State.state.Closed})
	if a.slot.State.state.Closed {
		if a.slot.State.repair != nil {
			a.slot.State.repair.Stop()
			a.slot.State.repair = nil
		}
		return
	}
	if a.slot.State.repair == nil {
		delay := time.Minute + rand.N(30*time.Second)
		a.slot.State.repair = time.AfterFunc(delay, func() { r.repair(a) })
	}
}

func (r *Runtime) repair(a *Activation) {
	for {
		err := r.do(context.Background(), a.slot.ID, func() error {
			if !r.Valid(a) || a.slot.State.state.Closed {
				return nil
			}
			a.slot.State.repair = nil
			r.project(context.Background(), a)
			return nil
		})
		if !errors.Is(err, actor.ErrBusy) || a.slot.Retired.Load() {
			return
		}
		time.Sleep(time.Second)
	}
}

func (r *Runtime) Load(ctx context.Context, a *Activation) (State, error) {
	return r.load(ctx, a, 0)
}

func (r *Runtime) LoadDetail(ctx context.Context, a *Activation, uid int64) (State, error) {
	if uid <= 0 {
		return State{}, ErrInvalid
	}
	return r.load(ctx, a, uid)
}

func (r *Runtime) load(ctx context.Context, a *Activation, uid int64) (State, error) {
	if a == nil || a.slot == nil {
		return State{}, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	if !a.slot.Admit(actorDepth - 1) {
		if !r.Valid(a) {
			return State{}, ownership.ErrFenced
		}
		return State{}, ErrReadBusy
	}
	defer a.slot.Release()

	var out State
	err := r.run(ctx, a, func() error {
		if a.slot.State.state.Version == 0 {
			return ErrMissing
		}
		s := a.slot.State.state
		if uid > 0 {
			s = s.projectDetail(uid)
		}
		out = s.clone()
		return nil
	})
	return out, err
}

func (r *Runtime) Execute(ctx context.Context, a *Activation, c Command, now int64) (State, error) {
	if a == nil || a.slot == nil || c.ID != a.slot.ID || c.Actor <= 0 {
		return State{}, ErrInvalid
	}
	var out State
	err := r.run(ctx, a, func() error {
		s := a.slot.State.state
		if s.Version == 0 && c.Action != Create {
			return ErrMissing
		}
		changed, err := s.apply(c, now)
		if err != nil {
			return err
		}
		if changed {
			s.Version = a.slot.State.state.Version
			if c.Action == Create || c.Action == Close {
				if err := r.commit(context.WithoutCancel(ctx), a, s); err != nil {
					return err
				}
			} else {
				r.stage(a, s)
			}
		}
		if c.Action == Create || c.Action == Close {
			r.project(ctx, a)
		}
		out = a.slot.State.state.clone()
		return nil
	})
	return out, err
}

func (r *Runtime) Stop(ctx context.Context) error {
	return r.host.Stop(ctx)
}

func (r *Runtime) do(ctx context.Context, id int64, fn func() error) error {
	return r.host.Do(ctx, id, func() error {
		r.running.Add(1)
		defer r.running.Add(-1)
		defer r.completed.Add(1)
		return fn()
	})
}

func (r *Runtime) doAddr(ctx context.Context, addr address, fn func() error) error {
	return r.host.DoScoped(ctx, addr.Scope, addr.Kind, addr.Key, func() error {
		r.running.Add(1)
		defer r.running.Add(-1)
		defer r.completed.Add(1)
		return fn()
	})
}

func (r *Runtime) List(ctx context.Context, uid int64, fn func() error) error {
	if uid <= 0 {
		return ErrInvalid
	}
	return r.doAddr(ctx, address{Scope: spaceScope, Kind: "directory", Key: uid}, fn)
}

func (r *Runtime) Watch(ctx context.Context, node ownership.Node) {
	probe := address{Scope: spaceScope, Kind: "watchdog", Key: 1}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var previous uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !node.Valid() {
				return
			}
			err := r.host.DoScoped(ctx, probe.Scope, probe.Kind, probe.Key, func() error {
				n := r.completed.Load()
				if r.running.Load() == 0 || n != previous {
					ownership.Progress(node)
				}
				previous = n
				return nil
			})
			if err != nil && !errors.Is(err, actor.ErrBusy) {
				return
			}
		}
	}
}
