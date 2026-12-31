package life

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
)

type Manager struct {
	*BuiltinEventFuncs
	log          *slog.Logger
	node         ownership.Node
	newContext   newContextFunc
	newPersister newPersisterFunc
	connectGuard func(context.Context) error
	attachGuard  func(context.Context, Persistent) error
	flightMu     sync.Mutex
	flights      map[int64]*workerFlight
	workers      *WorkerMap
	cold         chan struct{}
	admission    sync.RWMutex
	stopOnce     sync.Once
	closed       chan struct{}
	done         chan struct{}
	drainMu      sync.Mutex
	report       DrainReport
}

// DrainReport counts player lifecycles from cold load through worker exit.
type DrainReport struct {
	First    error // First failure that required retirement.
	Unknown  int   // Lifecycles ending with an unknown ownership outcome.
	Pending  int   // Active loads and workers, excluding queued requests.
	Complete bool  // Shutdown has finished waiting for admission and workers.
}

type newContextFunc func(context.Context, *Worker, Responsive) Context
type newPersisterFunc func(context.Context, int64, bool) (Persistent, bool, error)

func NewManager(logger *slog.Logger, node ownership.Node, newContext newContextFunc, newPersister newPersisterFunc) (*Manager, func() error) {
	m := &Manager{BuiltinEventFuncs: newBuiltinEventFuncs(), log: logger, node: node, newContext: newContext, newPersister: newPersister,
		flights: make(map[int64]*workerFlight), workers: NewWorkerMap(), cold: make(chan struct{}, 64), closed: make(chan struct{}), done: make(chan struct{})}
	// Arm before the first cold load can block the initial idle tick.
	ownership.Progress(node)
	go m.watch()
	return m, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), constants.ManagerStopTimeout)
		defer cancel()
		return m.Stop(ctx)
	}
}

func (m *Manager) oldestProgressAt() time.Time {
	var oldest time.Time
	m.flightMu.Lock()
	for _, f := range m.flights {
		if !f.started.IsZero() && (oldest.IsZero() || f.started.Before(oldest)) {
			oldest = f.started
		}
	}
	m.flightMu.Unlock()
	for _, w := range m.workers.snapshot() {
		if at := w.stallAt(); !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
	}
	return oldest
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
			if oldest := m.oldestProgressAt(); oldest.IsZero() {
				ownership.Progress(m.node)
			} else {
				ownership.ProgressAt(m.node, oldest)
			}
		}
	}
}

// SetConnectGuard installs optional pre-load and lock-held attach validation.
// Must be called during initialization before serving requests.
func (m *Manager) SetConnectGuard(pre func(context.Context) error, attach func(context.Context, Persistent) error) {
	m.connectGuard = pre
	m.attachGuard = attach
}

func (m *Manager) Connect(ctx context.Context, oid int64, r Responsive) (*Session, error) {
	if !IsGateContext(ctx) || xcontext.UIDOrZero(ctx) != oid || xcontext.OIDOrZero(ctx) != oid {
		return nil, ownership.ErrEnvelope
	}
	if m.connectGuard != nil {
		if err := m.connectGuard(ctx); err != nil {
			return nil, err
		}
	}
	w, err := m.worker(ctx, oid, r, true)
	if err != nil {
		return nil, err
	}
	s, err := w.attach(ctx, r)
	if !errors.Is(err, errWorkerIdleStopping) {
		return s, err
	}
	return m.reconnectAfterIdle(ctx, oid, r, w)
}

type workerLookupResult struct {
	w   *Worker
	err error
}

func (m *Manager) reconnectAfterIdle(ctx context.Context, oid int64, r Responsive, prev *Worker) (*Session, error) {
	var (
		waitCtx context.Context
		cancel  context.CancelFunc
	)
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		waitCtx, cancel = context.WithCancel(ctx)
	} else {
		waitCtx, cancel = context.WithTimeout(ctx, constants.WorkerPersistTimeout)
	}
	defer cancel()

	select {
	case <-prev.done:
	case <-m.closed:
		return nil, xerrors.ErrLifeStopped
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
	if prev.err != nil {
		return nil, prev.err
	}
	if err := waitCtx.Err(); err != nil {
		return nil, err
	}
	if !m.accepting() {
		return nil, xerrors.ErrLifeStopped
	}
	if !m.node.Valid() {
		return nil, ownership.ErrFenced
	}

	// A late load must finish cleanup in its original flight. Only the
	// waiting caller can attach, so cancellation never leaves a new session.
	resCh := make(chan workerLookupResult, 1)
	go func() {
		w, err := m.worker(waitCtx, oid, r, true)
		resCh <- workerLookupResult{w: w, err: err}
	}()

	var res workerLookupResult
	select {
	case res = <-resCh:
	case <-m.closed:
		return nil, xerrors.ErrLifeStopped
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
	if res.err != nil {
		return nil, res.err
	}
	s, err := res.w.attach(waitCtx, r)
	if errors.Is(err, errWorkerIdleStopping) {
		return nil, xerrors.ErrLifeStopped
	}
	return s, err
}

func (m *Manager) Execute(ctx context.Context, oid int64, r Responsive, f EventFunc) error {
	access, err := m.lookup(ctx, oid, r, IsDevContext(ctx))
	if err != nil {
		return err
	}
	w := access.worker
	queued, err := w.call(nil, job{ctx: ctx, reply: r, f: f, checkCancellation: !access.loaded})
	if !queued && !access.loaded {
		return err
	}
	w.mu.Lock()
	unbound := w.session == nil && w.idleUntil.IsZero()
	if unbound {
		w.stopIdleLocked()
	}
	w.mu.Unlock()
	if unbound {
		return errors.Join(err, w.Stop(ctx))
	}
	return err
}

func (m *Manager) worker(ctx context.Context, id int64, r Responsive, create bool) (*Worker, error) {
	access, err := m.lookup(ctx, id, r, create)
	return access.worker, err
}

// Only the caller that performed the load owns the initial offline work.
type workerAccess struct {
	worker *Worker
	loaded bool
}

func (m *Manager) lookup(ctx context.Context, id int64, r Responsive, create bool) (workerAccess, error) {
	if id <= 0 {
		return workerAccess{}, ownership.ErrMissing
	}
	for {
		if err := ctx.Err(); err != nil {
			return workerAccess{}, err
		}
		access, retry, err := m.admitWorker(ctx, id, r, create)
		if !retry {
			return access, err
		}
	}
}

type workerFlight struct {
	done    chan struct{}
	started time.Time
	worker  *Worker
	skipped bool // Only cancellation before load lets a follower compete again.
	err     error
}

func (f *workerFlight) wait(ctx context.Context) (*Worker, bool, error) {
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-f.done:
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		return f.worker, f.skipped, f.err
	}
}

// Release the read lock between attempts so Stop can take its snapshot.
func (m *Manager) admitWorker(ctx context.Context, id int64, r Responsive, create bool) (workerAccess, bool, error) {
	// Only shutdown takes the write lock.
	if !m.admission.TryRLock() {
		return workerAccess{}, false, xerrors.ErrLifeStopped
	}
	defer m.admission.RUnlock()
	if !m.accepting() {
		return workerAccess{}, false, xerrors.ErrLifeStopped
	}
	if !m.node.Valid() {
		return workerAccess{}, false, ownership.ErrFenced
	}

	done := ctx.Done()
	m.flightMu.Lock()
	select {
	case <-done:
		m.flightMu.Unlock()
		return workerAccess{}, false, ctx.Err()
	default:
	}
	if f := m.flights[id]; f != nil {
		m.flightMu.Unlock()
		w, retry, err := f.wait(ctx)
		return workerAccess{worker: w}, retry, err
	}
	f := &workerFlight{done: make(chan struct{}), started: time.Now()}
	m.flights[id] = f
	m.flightMu.Unlock()
	defer func() {
		m.flightMu.Lock()
		if f.worker == nil && f.err == nil {
			// A panic or Goexit aborted the leader before it returned a result.
			f.err = errors.New("player load aborted")
		}
		if m.flights[id] == f {
			delete(m.flights, id)
		}
		close(f.done)
		m.flightMu.Unlock()
	}()

	if w := m.workers.Get(id); w != nil {
		f.worker = w
		return workerAccess{worker: w}, false, nil
	}
	f.worker, f.skipped, f.err = m.loadCold(ctx, id, r, create)
	return workerAccess{worker: f.worker, loaded: f.err == nil}, false, f.err
}

func (m *Manager) loadCold(ctx context.Context, id int64, r Responsive, create bool) (*Worker, bool, error) {
	select {
	case m.cold <- struct{}{}:
		defer func() { <-m.cold }()
	case <-m.closed:
		return nil, false, xerrors.ErrLifeStopped
	case <-ctx.Done():
		return nil, true, ctx.Err()
	}
	if !m.accepting() {
		return nil, false, xerrors.ErrLifeStopped
	}
	if !m.node.Valid() {
		return nil, false, ownership.ErrFenced
	}
	activate, cancel := context.WithTimeout(ctx, constants.WorkerPersistTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	m.drainMu.Lock()
	m.report.Pending++
	m.drainMu.Unlock()
	// A published worker owns the decrement even if it exits before load returns.
	var w *Worker
	var err error
	defer func() {
		if w == nil {
			m.finishLifecycle(err, false)
		}
	}()
	w, err = m.load(activate, id, r, create)
	return w, false, err
}

func (m *Manager) load(ctx context.Context, id int64, r Responsive, create bool) (*Worker, error) {
	p, born, err := m.newPersister(ctx, id, create)
	if err != nil {
		return nil, err
	}
	w := &Worker{mgr: m, p: p, events: make(chan job, constants.WorkerEventSize), stop: make(chan struct{}), done: make(chan struct{})}
	w.lastBeat.Store(time.Now().UnixNano())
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

func (m *Manager) finishLifecycle(err error, activated bool) {
	// Error matching can invoke arbitrary code. Keep it outside the report lock.
	unknown := errors.Is(err, ownership.ErrUnknown)
	retire := unknown || (activated && err != nil && !errors.Is(err, ownership.ErrFenced) && !errors.Is(err, ownership.ErrClosed))
	m.drainMu.Lock()
	m.report.Pending--
	if unknown {
		m.report.Unknown++
	}
	if retire && m.report.First == nil {
		m.report.First = err
	}
	m.drainMu.Unlock()
	if retire {
		m.node.Retire()
	}
}

// DrainReport returns a snapshot without waiting for shutdown.
func (m *Manager) DrainReport() DrainReport {
	m.drainMu.Lock()
	defer m.drainMu.Unlock()
	report := m.report
	select {
	case <-m.done:
		report.Complete = true
	default:
	}
	return report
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
		return m.DrainReport().First
	case <-ctx.Done():
		m.node.Retire()
		return ctx.Err()
	}
}
