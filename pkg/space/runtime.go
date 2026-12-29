package space

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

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

type Runtime struct {
	store     Store
	group     *actor.Group[address]
	report    func(int64, error)
	cold      chan struct{}
	mu        sync.Mutex
	active    map[int64]*Activation
	running   atomic.Int64
	completed atomic.Uint64
}

// Only the actor touches the snapshot and checkpoint. References and idle
// callbacks span streams, so they use the runtime mutex.
type Activation struct {
	id       int64
	token    ownership.Token
	Window   ownership.Window
	retired  atomic.Bool
	readers  atomic.Int32
	refs     int
	idle     *time.Timer
	repair   *time.Timer
	state    State
	pending  *checkpoint
	deadline time.Time
}

func (a *Activation) Token() ownership.Token { return a.token }

func NewRuntime(store Store, report func(int64, error)) *Runtime {
	return &Runtime{store: store, group: actor.New[address](maxActive, actorDepth), report: report,
		cold: make(chan struct{}, 64), active: make(map[int64]*Activation)}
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
	return a != nil && !a.retired.Load() && r.store.Valid(a.token)
}

func (r *Runtime) Bind(ctx context.Context, id int64, create bool) (*Activation, error) {
	if id <= 0 {
		return nil, ErrInvalid
	}
	var a *Activation
	err := r.do(ctx, roomAddress(id), func() error {
		r.mu.Lock()
		a = r.active[id]
		r.mu.Unlock()
		if a == nil {
			var err error
			a, err = r.acquire(ctx, id, create)
			if err != nil {
				return err
			}
		} else if a.retired.Load() {
			return ownership.ErrUnknown
		}
		if !r.Valid(a) {
			return ownership.ErrFenced
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		a.cancelIdleLocked()
		a.refs++
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *Runtime) acquire(ctx context.Context, id int64, create bool) (*Activation, error) {
	select {
	case r.cold <- struct{}{}:
		defer func() { <-r.cold }()
	default:
		return nil, actor.ErrBusy
	}
	// Reserve capacity before I/O. Only this key's actor may publish the slot.
	r.mu.Lock()
	if len(r.active) >= maxActive {
		r.mu.Unlock()
		return nil, actor.ErrBusy
	}
	a := &Activation{id: id}
	r.active[id] = a
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	t, s, err := r.store.Acquire(ctx, id, create)
	if err != nil {
		if errors.Is(err, ownership.ErrUnknown) {
			a.retired.Store(true)
		} else {
			r.mu.Lock()
			delete(r.active, id)
			r.mu.Unlock()
		}
		return nil, err
	}
	a.token, a.state = t, s
	if s.ID != id || s.Version < 0 || s.Closed || !r.Valid(a) {
		return nil, r.retire(a, ownership.ErrFenced)
	}
	if s.Version > 0 {
		r.project(ctx, a)
	}
	if err := ctx.Err(); err != nil {
		r.mu.Lock()
		r.startIdle(a)
		r.mu.Unlock()
		return nil, err
	}
	return a, nil
}

func (r *Runtime) Unbind(a *Activation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.refs--
	if a.refs == 0 && !a.retired.Load() {
		r.startIdle(a)
	}
}

func (r *Runtime) startIdle(a *Activation) {
	var timer *time.Timer
	timer = time.AfterFunc(idleDelay, func() {
		entered := false
		err := r.do(context.Background(), roomAddress(a.id), func() error {
			entered = true
			r.mu.Lock()
			current := a.idle == timer && a.refs == 0 && r.active[a.id] == a
			r.mu.Unlock()
			if !current {
				return nil
			}
			return r.unload(context.Background(), a)
		})
		if err == nil || (!entered && errors.Is(err, actor.ErrStopped)) {
			return
		}
		if entered || !errors.Is(err, actor.ErrBusy) {
			r.report(a.id, err)
			return
		}
		r.mu.Lock()
		if a.idle == timer {
			timer.Reset(time.Second)
		}
		r.mu.Unlock()
	})
	a.idle = timer
}

func (r *Runtime) retire(a *Activation, err error) error {
	a.retired.Store(true)
	if a.repair != nil {
		a.repair.Stop()
		a.repair = nil
	}
	a.cancelCheckpoint()
	r.mu.Lock()
	defer r.mu.Unlock()
	a.cancelIdleLocked()
	// Keep unconfirmed operations pinned. Only the owner store can resolve them.
	resolved := err == nil || errors.Is(err, ownership.ErrFenced) || errors.Is(err, ownership.ErrClosed)
	if resolved && r.active[a.id] == a {
		delete(r.active, a.id)
	}
	return err
}

func (a *Activation) cancelIdleLocked() {
	if a.idle != nil {
		a.idle.Stop()
		a.idle = nil
	}
}

func (a *Activation) cancelCheckpoint() {
	if a.pending != nil {
		a.pending.timer.Stop()
		a.pending.cancel()
		a.pending = nil
	}
}

func (r *Runtime) commit(ctx context.Context, a *Activation, next State) error {
	a.cancelCheckpoint()
	if !r.Valid(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := r.store.Save(ctx, a.token, next); err != nil {
		return r.retire(a, err)
	}
	if !r.Valid(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	next.Version++
	a.state = next
	return nil
}

func (r *Runtime) stage(a *Activation, s State) {
	a.state = s
	if a.pending != nil {
		return
	}
	a.deadline = time.Now().Add(checkpointDelay)
	pending := new(checkpoint)
	pending.wake, pending.cancel = context.WithCancel(context.Background())
	a.pending = pending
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
		err := r.do(p.wake, roomAddress(a.id), func() error {
			entered = true
			if a.pending != p {
				return nil
			}
			// Commit cancels this wakeup before saving.
			return r.commit(context.Background(), a, a.state)
		})
		if err == nil {
			return
		}
		if !entered && (errors.Is(err, actor.ErrStopped) || errors.Is(err, p.wake.Err())) {
			return
		}
		if entered || !errors.Is(err, actor.ErrBusy) {
			r.report(a.id, err)
			return
		}
		if a.retired.Load() {
			return
		}
		// An occupied queue also checks the deadline before each command.
		select {
		case <-p.wake.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (r *Runtime) run(ctx context.Context, a *Activation, fn func() error) error {
	if a == nil {
		return ownership.ErrFenced
	}
	return r.do(ctx, roomAddress(a.id), func() error {
		if !r.Valid(a) {
			return ownership.ErrFenced
		}
		if a.pending != nil && !time.Now().Before(a.deadline) {
			if err := r.commit(context.Background(), a, a.state); err != nil {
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

// Projection needs only committed room identity and open/closed status.
func (r *Runtime) project(ctx context.Context, a *Activation) {
	if !r.Valid(a) || a.state.Version == 0 {
		return
	}
	r.store.Project(ctx, a.token, State{ID: a.id, Version: a.state.Version, Closed: a.state.Closed})
	if a.state.Closed {
		if a.repair != nil {
			a.repair.Stop()
			a.repair = nil
		}
		return
	}
	if a.repair == nil {
		// Spread repair attempts across 30 seconds even after a mass reconnect.
		delay := time.Minute + rand.N(30*time.Second)
		a.repair = time.AfterFunc(delay, func() { r.repair(a) })
	}
}

func (r *Runtime) repair(a *Activation) {
	for {
		err := r.do(context.Background(), roomAddress(a.id), func() error {
			if !r.Valid(a) || a.state.Closed {
				return nil
			}
			a.repair = nil
			r.project(context.Background(), a)
			return nil
		})
		if !errors.Is(err, actor.ErrBusy) || a.retired.Load() {
			return
		}
		time.Sleep(time.Second)
	}
}

// Count running and waiting reads together, leaving one slot for other work.
func (a *Activation) admitRead() bool {
	for {
		n := a.readers.Load()
		if n >= actorDepth-1 {
			return false
		}
		if a.readers.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (r *Runtime) Load(ctx context.Context, a *Activation) (State, error) {
	return r.load(ctx, a, 0)
}

// LoadDetail projects a room detail snapshot for uid before cloning slices.
// It is intended only for Detail reads after caller identity and binding are verified.
func (r *Runtime) LoadDetail(ctx context.Context, a *Activation, uid int64) (State, error) {
	if uid <= 0 {
		return State{}, ErrInvalid
	}
	return r.load(ctx, a, uid)
}

func (r *Runtime) load(ctx context.Context, a *Activation, uid int64) (State, error) {
	if a == nil {
		return State{}, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	if !a.admitRead() {
		if !r.Valid(a) {
			return State{}, ownership.ErrFenced
		}
		return State{}, ErrReadBusy
	}
	defer a.readers.Add(-1)

	var out State
	err := r.run(ctx, a, func() error {
		if a.state.Version == 0 {
			return ErrMissing
		}
		s := a.state
		if uid > 0 {
			s = s.projectDetail(uid)
		}
		out = s.clone()
		return nil
	})
	return out, err
}

func (r *Runtime) Execute(ctx context.Context, a *Activation, c Command, now int64) (State, error) {
	if a == nil || c.ID != a.id || c.Actor <= 0 {
		return State{}, ErrInvalid
	}
	var out State
	err := r.run(ctx, a, func() error {
		s := a.state
		if s.Version == 0 && c.Action != Create {
			return ErrMissing
		}
		changed, err := s.apply(c, now)
		if err != nil {
			return err
		}
		if changed {
			s.Version = a.state.Version
			if c.Action == Create || c.Action == Close {
				// Finish admitted critical writes even when the stream disappears.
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
		out = a.state.clone()
		return nil
	})
	return out, err
}

func (r *Runtime) unload(ctx context.Context, a *Activation) error {
	if a.retired.Load() {
		return ownership.ErrUnknown
	}
	if !r.Valid(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	if a.pending != nil {
		if err := r.commit(ctx, a, a.state); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return r.retire(a, r.store.Release(ctx, a.id, a.token, a.state.Version))
}

// Stop closes admission, waits for accepted work, then starts the final budget.
func (r *Runtime) Stop(ctx context.Context) error {
	r.group.Stop()
	ctx, cancel := context.WithTimeout(ctx, stopCheckpointTimeout)
	defer cancel()
	var result error
	for _, a := range r.active {
		if err := r.unload(ctx, a); err != nil {
			r.report(a.id, err)
			result = errors.Join(result, err)
		}
	}
	return result
}

func (r *Runtime) do(ctx context.Context, addr address, fn func() error) error {
	return r.group.Do(ctx, addr, func() error {
		r.running.Add(1)
		defer r.running.Add(-1)
		defer r.completed.Add(1)
		return fn()
	})
}

// Directory requests share shutdown admission but never occupy a room key.
func (r *Runtime) List(ctx context.Context, uid int64, fn func() error) error {
	if uid <= 0 {
		return ErrInvalid
	}
	return r.do(ctx, address{Scope: spaceScope, Kind: "directory", Key: uid}, fn)
}

// Probe the same admission path when idle. With work in flight require a
// completed callback before reporting progress to the lease watchdog.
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
			err := r.group.Do(ctx, probe, func() error {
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
