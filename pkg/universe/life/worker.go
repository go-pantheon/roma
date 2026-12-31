package life

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/constants"
)

var errWorkerIdleStopping = errors.New("player worker idle stopping")

type job struct {
	ctx               context.Context
	reply             Responsive
	f                 EventFunc
	done              chan error
	checkCancellation bool
}

type Worker struct {
	mgr           *Manager
	p             Persistent
	window        ownership.Window
	events        chan job
	stop, done    chan struct{}
	err           error
	dirty         bool
	checkpointErr error
	opDepth       int
	inFlightSince atomic.Int64
	lastBeat      atomic.Int64

	// mu orders stream replacement, queue admission and the start of shutdown.
	// The actor alone executes jobs, checkpoints, drains and releases.
	mu        sync.Mutex
	session   *Session
	idleUntil time.Time
	stopping  bool
	idleStop  bool
}

type Session struct {
	w       *Worker
	ctx     context.Context
	reply   Responsive
	referer string
	closed  chan struct{}
}

// Referer reports the current gate connection referer, or empty when detached.
// It describes the active session only and must not be used for replies or authorization.
func (w *Worker) Referer() string {
	w.mu.Lock()
	s := w.session
	w.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.referer
}

func (w *Worker) ID() int64 { return w.p.ID() }
func (w *Worker) HasSession() bool {
	w.mu.Lock()
	has := w.session != nil
	w.mu.Unlock()
	return has
}
func (w *Worker) WaitStopped() <-chan struct{} { return w.done }

func (w *Worker) beginOp() func() {
	if w.opDepth == 0 {
		w.inFlightSince.Store(time.Now().UnixNano())
	}
	w.opDepth++
	return func() {
		w.opDepth--
		if w.opDepth == 0 {
			w.inFlightSince.Store(0)
			w.lastBeat.Store(time.Now().UnixNano())
		}
	}
}

func (w *Worker) stallAt() time.Time {
	if started := w.inFlightSince.Load(); started != 0 {
		return time.Unix(0, started)
	}
	if beat := w.lastBeat.Load(); beat != 0 {
		return time.Unix(0, beat)
	}
	return time.Time{}
}
func (s *Session) Done() <-chan struct{}  { return s.closed }
func (s *Session) Token() ownership.Token { return s.w.p.Token() }
func (s *Session) Valid() bool {
	select {
	case <-s.closed:
		return false
	default:
		return s.w.p.Valid()
	}
}

type onlineSinceKey struct{}

// OnlineSince reports the start of the current uninterrupted binding, or zero outside a session.
func OnlineSince(ctx context.Context) time.Time {
	since, _ := ctx.Value(onlineSinceKey{}).(time.Time)
	return since
}

func (w *Worker) attach(ctx context.Context, r Responsive) (*Session, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !w.mgr.accepting() {
		return nil, xerrors.ErrLifeStopped
	}
	if !w.mgr.node.Valid() {
		return nil, ownership.ErrFenced
	}
	if w.stopping {
		if w.idleStop {
			return nil, errWorkerIdleStopping
		}
		return nil, xerrors.ErrLifeStopped
	}
	if !w.p.Valid() {
		return nil, ownership.ErrFenced
	}
	if w.mgr.attachGuard != nil {
		if err := w.mgr.attachGuard(ctx, w.p); err != nil {
			return nil, err
		}
	}
	since := time.Now()
	if w.session != nil {
		since = OnlineSince(w.session.ctx)
		close(w.session.closed)
	}
	bound := context.WithValue(context.WithoutCancel(ctx), onlineSinceKey{}, since)
	s := &Session{w: w, ctx: bound, reply: r, referer: xcontext.GateReferer(ctx), closed: make(chan struct{})}
	w.session = s
	w.idleUntil = time.Time{}
	return s, nil
}

func (s *Session) Close() {
	w := s.w
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session == s {
		close(s.closed)
		w.session = nil
		w.idleUntil = time.Now().Add(constants.WorkerReconnectGrace)
	}
}

func (s *Session) Call(f func(Context, *ownership.Window) error) error {
	_, err := s.w.call(s, job{ctx: s.ctx, reply: s.reply, f: func(c Context) error { return f(c, &s.w.window) }})
	return err
}

func (w *Worker) call(s *Session, j job) (bool, error) {
	j.done = make(chan error, 1)
	if err := w.enqueue(s, j); err != nil {
		return false, err
	}
	return true, w.waitResult(j)
}

func (w *Worker) waitResult(j job) error {
	select {
	case err := <-j.done:
		return err
	case <-w.done:
		if w.err != nil {
			return w.err
		}
		select {
		case err := <-j.done:
			return err
		default:
			return xerrors.ErrLifeStopped
		}
	}
}

func (w *Worker) enqueue(s *Session, j job) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || !w.mgr.accepting() || (s != nil && w.session != s) {
		return xerrors.ErrLifeStopped
	}
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	// Admission commits the job. Cancellation after this point cannot detach it.
	if j.checkCancellation {
		if err := j.ctx.Err(); err != nil {
			return err
		}
	}
	select {
	case w.events <- j:
		return nil
	default:
		return errors.New("player event queue full")
	}
}

type emitter struct {
	w     *Worker
	ctx   context.Context
	reply Responsive
}

func (e *emitter) EmitEventFunc(f EventFunc) error {
	return e.w.enqueue(nil, job{ctx: e.ctx, reply: e.reply, f: f})
}

func (e *emitter) EmitEvent(t WorkerEventType, args ...WithArg) error {
	switch t {
	case EventTypeSecondTick:
		return e.EmitEventFunc(e.w.mgr.secondTick)
	case EventTypeMinuteTick:
		return e.EmitEventFunc(e.w.mgr.minuteTick)
	}
	handlers := e.w.mgr.custom.get(t)
	if len(handlers) == 0 {
		return errors.New("unknown player event")
	}
	arg := new(EventArg)
	for _, a := range args {
		a(arg)
	}
	return e.EmitEventFunc(func(c Context) error {
		var err error
		for _, f := range handlers {
			err = errors.Join(err, f(c, arg))
		}
		return err
	})
}

// Only the caller starting a normal drain after offline work or idle expiry
// may let Connect wait for this worker. Release can invalidate p before done.
func (w *Worker) stopIdleLocked() {
	if w.stopping {
		return
	}
	w.idleStop = w.mgr.accepting() && w.p.Valid() && w.mgr.node.Valid()
	w.stopLocked()
}

func (w *Worker) stopLocked() {
	if w.stopping {
		return
	}
	w.stopping = true
	close(w.stop)
	if w.session != nil {
		close(w.session.closed)
		w.session = nil
	}
}

func (w *Worker) Stop(ctx context.Context) error {
	w.mu.Lock()
	w.stopLocked()
	w.mu.Unlock()
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Worker) run() {
	w.err = xsync.Run(w.loop)
	w.mu.Lock()
	w.stopLocked()
	w.mu.Unlock()
	if w.err != nil {
		w.mgr.log.Warn("player stopped", "kind", sli.ClassifyError(w.err))
	}
	w.mgr.finishLifecycle(w.err, true)
	w.mgr.workers.removeWorker(w)
	close(w.done)
}

func (w *Worker) loop() error {
	second := time.NewTicker(constants.WorkerSecondTickDuration)
	minute := time.NewTicker(constants.WorkerMinuteTickDuration)
	save := time.NewTicker(constants.WorkerPersistTickDuration)
	defer second.Stop()
	defer minute.Stop()
	defer save.Stop()
	for {
		select {
		case <-w.stop:
			return w.drain()
		case j := <-w.events:
			if err := w.execute(j); err != nil {
				return err
			}
		case <-second.C:
			if err := w.tick(w.mgr.secondTick); err != nil {
				return err
			}
		case <-minute.C:
			if err := w.tick(w.mgr.minuteTick); err != nil {
				return err
			}
		case <-save.C:
			if err := w.checkpoint(); err != nil {
				return err
			}
		}
	}
}

func (w *Worker) tick(f EventFunc) error {
	defer w.beginOp()()
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	w.mu.Lock()
	s := w.session
	if s == nil && !w.idleUntil.IsZero() && !time.Now().Before(w.idleUntil) {
		w.stopIdleLocked()
	}
	w.mu.Unlock()
	if s == nil || !w.mgr.accepting() {
		return nil
	}
	return w.execute(job{ctx: s.ctx, reply: s.reply, f: f})
}

func (w *Worker) execute(j job) error {
	defer w.beginOp()()
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	c := w.mgr.newContext(j.ctx, w, j.reply)
	err := j.f(c)
	if w.checkpointErr != nil {
		return w.checkpointErr
	}
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	changed, immediate := c.Changes()
	w.dirty = w.dirty || changed
	if immediate {
		if saveErr := w.checkpoint(); saveErr != nil {
			return saveErr
		}
	}
	if j.done != nil {
		j.done <- err
	} else if err != nil {
		w.mgr.log.Warn("player event failed", "kind", sli.ClassifyError(err))
	}
	return nil
}

func (w *Worker) checkpoint() error {
	defer w.beginOp()()
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	if !w.dirty {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), constants.WorkerPersistTimeout)
	defer cancel()
	if err := w.p.Save(ctx); err != nil {
		return err
	}
	w.dirty = false
	return nil
}

func (w *Worker) drain() error {
	if w.checkpointErr != nil {
		return w.checkpointErr
	}
	for len(w.events) > 0 {
		if err := w.execute(<-w.events); err != nil {
			return err
		}
	}
	if err := w.checkpoint(); err != nil {
		return err
	}
	return w.release()
}

func (w *Worker) release() error {
	defer w.beginOp()()
	if !w.p.Valid() {
		return ownership.ErrFenced
	}
	ctx, cancel := context.WithTimeout(context.Background(), constants.WorkerPersistTimeout)
	defer cancel()
	return w.p.Release(ctx)
}
