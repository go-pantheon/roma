package life

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/data"
	"golang.org/x/sync/singleflight"
)

type Manager struct {
	*BuiltinEventFuncs
	log          *slog.Logger
	node         ownership.Node
	pusher       *data.PushRepo
	newContext   newContextFunc
	newPersister newPersisterFunc
	group        singleflight.Group
	workers      *WorkerMap
	cold         chan struct{}
	admission    sync.RWMutex
	stopOnce     sync.Once
	closed       chan struct{}
	done         chan struct{}
	stopErrMu    sync.Mutex
	stopErr      error
}

type newContextFunc func(context.Context, *Worker, Responsive) Context
type newPersisterFunc func(context.Context, int64, bool) (Persistent, bool, error)

func NewManager(logger *slog.Logger, node ownership.Node, pusher *data.PushRepo, newContext newContextFunc, newPersister newPersisterFunc) (*Manager, func() error) {
	m := &Manager{BuiltinEventFuncs: newBuiltinEventFuncs(), log: logger, node: node, pusher: pusher, newContext: newContext, newPersister: newPersister,
		workers: NewWorkerMap(), cold: make(chan struct{}, 64), closed: make(chan struct{}), done: make(chan struct{})}
	// Arm before the first cold load can block the initial idle tick.
	ownership.Progress(node)
	go m.watch()
	return m, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), constants.ManagerStopTimeout)
		defer cancel()
		return m.Stop(ctx)
	}
}

func (m *Manager) watch() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.closed:
			return
		case <-ticker.C:
			if !m.node.Valid() {
				m.shutdown()
				return
			}
			// A resident player reports progress from its event loop, including idle ticks.
			if m.workers.SimilarCount() == 0 && len(m.cold) == 0 {
				ownership.Progress(m.node)
			}
		}
	}
}

func (m *Manager) Connect(ctx context.Context, oid int64, r Responsive) (*Session, error) {
	if !IsGateContext(ctx) || xcontext.UIDOrZero(ctx) != oid || xcontext.OIDOrZero(ctx) != oid {
		return nil, ownership.ErrEnvelope
	}
	w, err := m.worker(ctx, oid, r, true)
	if err != nil {
		return nil, err
	}
	return w.attach(ctx, r)
}

func (m *Manager) Execute(ctx context.Context, oid int64, r Responsive, f EventFunc) error {
	w, err := m.worker(ctx, oid, r, IsDevContext(ctx))
	if err != nil {
		return err
	}
	err = w.call(nil, job{ctx: ctx, reply: r, f: f})
	w.mu.Lock()
	unbound := w.session == nil && w.idleUntil.IsZero()
	if unbound {
		w.stopLocked()
	}
	w.mu.Unlock()
	if unbound {
		return errors.Join(err, w.Stop(ctx))
	}
	return err
}

func (m *Manager) worker(ctx context.Context, id int64, r Responsive, create bool) (*Worker, error) {
	if id <= 0 {
		return nil, ownership.ErrMissing
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		w, retry, err := m.admitWorker(ctx, id, r, create)
		if !retry {
			return w, err
		}
	}
}

type canceledBeforeLoad struct{}

// Release the read lock between attempts so Stop can take its snapshot.
func (m *Manager) admitWorker(ctx context.Context, id int64, r Responsive, create bool) (*Worker, bool, error) {
	m.admission.RLock()
	defer m.admission.RUnlock()
	if !m.accepting() {
		return nil, false, xerrors.ErrLifeStopped
	}
	if !m.node.Valid() {
		return nil, false, ownership.ErrFenced
	}
	leader := false
	v, err, _ := m.group.Do(strconv.FormatInt(id, 10), func() (any, error) {
		leader = true
		if w := m.workers.Get(id); w != nil {
			return w, nil
		}
		select {
		case m.cold <- struct{}{}:
			defer func() { <-m.cold }()
		case <-m.closed:
			return nil, xerrors.ErrLifeStopped
		case <-ctx.Done():
			return canceledBeforeLoad{}, ctx.Err()
		}
		if !m.accepting() {
			return nil, xerrors.ErrLifeStopped
		}
		if !m.node.Valid() {
			return nil, ownership.ErrFenced
		}
		activate, cancel := context.WithTimeout(ctx, constants.WorkerPersistTimeout)
		defer cancel()
		if err := ctx.Err(); err != nil {
			return canceledBeforeLoad{}, err
		}
		w, err := m.load(activate, id, r, create)
		if errors.Is(err, ownership.ErrUnknown) {
			m.retire(err)
		}
		return w, err
	})
	if !leader {
		if _, skipped := v.(canceledBeforeLoad); skipped {
			return nil, true, nil
		}
		// The loader still owns cleanup of a successful offline activation.
		if err == nil {
			err = ctx.Err()
		}
	}
	if err != nil {
		return nil, false, err
	}
	return v.(*Worker), false, nil
}

func (m *Manager) load(ctx context.Context, id int64, r Responsive, create bool) (*Worker, error) {
	p, born, err := m.newPersister(ctx, id, create)
	if err != nil {
		return nil, err
	}
	w := &Worker{mgr: m, p: p, events: make(chan job, constants.WorkerEventSize), stop: make(chan struct{}), done: make(chan struct{})}
	err = xsync.Run(func() error {
		if !p.Valid() {
			return ownership.ErrFenced
		}
		c := m.newContext(ctx, w, r)
		if born {
			for _, f := range m.onCreatedEventFuncs {
				if err := f(c); err != nil {
					return err
				}
			}
		}
		for _, f := range m.onLoadEventFuncs {
			if err := f(c); err != nil {
				return err
			}
		}
		changed, immediate := c.Changes()
		w.dirty = born || changed
		if born || immediate {
			return w.checkpoint()
		}
		return nil
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(err, ownership.ErrUnknown) || errors.Is(err, ownership.ErrFenced) {
			return nil, err
		}
		return nil, errors.Join(err, w.release())
	}
	if !p.Valid() {
		return nil, ownership.ErrFenced
	}
	if IsGateContext(ctx) {
		w.idleUntil = time.Now().Add(constants.WorkerReconnectGrace)
	}
	m.workers.Set(id, w)
	go w.run()
	return w, nil
}

func (m *Manager) accepting() bool {
	select {
	case <-m.closed:
		return false
	default:
		return true
	}
}

// Record the first failure before retirement can trigger a snapshot without this worker.
func (m *Manager) retire(err error) {
	m.stopErrMu.Lock()
	if m.stopErr == nil {
		m.stopErr = err
	}
	m.stopErrMu.Unlock()
	m.node.Retire()
}

func (m *Manager) shutdown() {
	m.stopOnce.Do(func() {
		close(m.closed)
		go func() {
			m.admission.Lock()
			workers := m.workers.snapshot()
			m.admission.Unlock()
			for _, w := range workers {
				w.mu.Lock()
				w.stopLocked()
				w.mu.Unlock()
			}
			for _, w := range workers {
				<-w.done
			}
			close(m.done)
		}()
	})
}

func (m *Manager) Stop(ctx context.Context) error {
	m.shutdown()
	select {
	case <-m.done:
		m.stopErrMu.Lock()
		defer m.stopErrMu.Unlock()
		return m.stopErr
	case <-ctx.Done():
		m.node.Retire()
		return ctx.Err()
	}
}

func (m *Manager) Pusher() *data.PushRepo { return m.pusher }
