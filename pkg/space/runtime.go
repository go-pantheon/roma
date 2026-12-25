package space

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
)

const (
	checkpointDelay       = 100 * time.Millisecond
	stopCheckpointTimeout = 10 * time.Second
	writeTimeout          = 2 * time.Second
	maxDirty              = 4096
)

type pending struct {
	base     int64
	state    State
	deadline time.Time
	timer    *time.Timer
}

// Runtime retains only speculative snapshots. The first mutation sets the
// deadline. More traffic cannot extend it. Clean keys cost no resident worker.
type Runtime struct {
	store  Store
	group  *actor.Group[int64]
	report func(int64, error)
	mu     sync.Mutex
	dirty  map[int64]*pending
}

func NewRuntime(store Store, report func(int64, error)) *Runtime {
	return &Runtime{store: store, group: actor.New[int64](maxDirty, 64), report: report, dirty: make(map[int64]*pending)}
}

func (s State) clone() State {
	s.Members = slices.Clone(s.Members)
	s.Invitees = slices.Clone(s.Invitees)
	s.Requests = slices.Clone(s.Requests)
	return s
}

func (r *Runtime) lookup(id int64) *pending {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dirty[id]
}

func (r *Runtime) forget(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.dirty[id]; p != nil {
		p.timer.Stop()
		delete(r.dirty, id)
	}
}

// A conflict or an unknown result invalidates the provisional view. Never
// replay the command on top of a newer revision from a different owner.
func (r *Runtime) commit(ctx context.Context, base int64, s State) error {
	defer r.forget(s.ID)
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return r.store.Commit(ctx, base, s)
}

func (r *Runtime) checkpoint(id int64, p *pending) {
	err := r.group.Do(context.Background(), id, func() error {
		if r.lookup(id) != p {
			return nil
		}
		return r.commit(context.Background(), p.base, p.state)
	})
	if errors.Is(err, actor.ErrBusy) {
		r.mu.Lock()
		if r.dirty[id] == p {
			p.timer.Reset(time.Millisecond * 10)
		}
		r.mu.Unlock()
	} else if err != nil && !errors.Is(err, actor.ErrStopped) {
		r.report(id, err)
	}
}

func (r *Runtime) stage(base int64, s State) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.dirty[s.ID]; p != nil {
		p.state = s
		return nil
	}
	if len(r.dirty) >= maxDirty {
		return actor.ErrBusy
	}
	p := &pending{base: base, state: s, deadline: time.Now().Add(checkpointDelay)}
	r.dirty[s.ID] = p
	p.timer = time.AfterFunc(checkpointDelay, func() { r.checkpoint(s.ID, p) })
	return nil
}

func (r *Runtime) load(ctx context.Context, id int64) (State, int64, error) {
	s, err := r.store.Load(ctx, id)
	if err == nil && (s.ID != id || s.Version <= 0) {
		return State{}, 0, ErrInvalid
	}
	return s, s.Version, err
}

func (r *Runtime) read(ctx context.Context, id int64, refresh bool) (State, int64, error) {
	p := r.lookup(id)
	if p == nil {
		return r.load(ctx, id)
	}
	base := p.base
	if !time.Now().Before(p.deadline) {
		if err := r.commit(context.Background(), base, p.state); err != nil {
			return State{}, 0, err
		}
		base = p.state.Version
	}
	if !refresh {
		return p.state, base, nil
	}

	// Detail and create retries repair the directory through Load. Keep
	// provisional membership only while its durable base still matches.
	s, version, err := r.load(ctx, id)
	if errors.Is(err, ErrMissing) {
		r.forget(id)
		return State{}, 0, ErrConflict
	}
	if err != nil {
		return State{}, 0, err
	}
	if version == base && !s.Closed {
		return p.state, base, nil
	}
	r.forget(id)
	if version < base {
		return State{}, 0, ErrConflict
	}
	return s, version, nil
}

func (r *Runtime) Load(ctx context.Context, id int64) (State, error) {
	var out State
	err := r.group.Do(ctx, id, func() error {
		s, _, err := r.read(ctx, id, true)
		if err == nil {
			out = s.clone()
		}
		return err
	})
	return out, err
}

func (r *Runtime) Execute(ctx context.Context, c Command, now int64) (State, error) {
	if c.ID <= 0 || c.Actor <= 0 {
		return State{}, ErrInvalid
	}
	var out State
	err := r.group.Do(ctx, c.ID, func() error {
		s, base, err := r.read(ctx, c.ID, c.Action == Create)
		if errors.Is(err, ErrMissing) && c.Action == Create {
			s = State{ID: c.ID}
			base = 0
		} else if err != nil {
			return err
		}
		prior := s.Version
		changed, err := s.apply(c, now)
		if err != nil {
			return err
		}
		if changed {
			s.Version = prior + 1
			if c.Action == Create || c.Action == Close {
				err = r.commit(ctx, base, s)
			} else {
				err = r.stage(base, s)
			}
			if err != nil {
				return err
			}
		}
		out = s.clone()
		return nil
	})
	return out, err
}

// Stop closes admission and drains accepted work before starting the final
// checkpoint budget. It must complete before the shard is surrendered.
func (r *Runtime) Stop(ctx context.Context) error {
	r.group.Stop()
	ctx, cancel := context.WithTimeout(ctx, stopCheckpointTimeout)
	defer cancel()

	var result error
	for _, p := range r.dirty {
		if err := r.commit(ctx, p.base, p.state); err != nil {
			r.report(p.state.ID, err)
			result = errors.Join(result, err)
		}
	}
	return result
}
