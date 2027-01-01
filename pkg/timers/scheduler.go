package timers

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

// OutcomeKind defines what the scheduler does after invoking a task handler.
type OutcomeKind int

const (
	OutcomeComplete OutcomeKind = iota
	OutcomeReschedule
	OutcomeDefer
)

// Outcome captures a handler's requested state transition after Checkpoint.
type Outcome struct {
	Kind    OutcomeKind
	NextDue time.Time
}

func Complete() Outcome                 { return Outcome{Kind: OutcomeComplete} }
func Reschedule(next time.Time) Outcome { return Outcome{Kind: OutcomeReschedule, NextDue: next} }
func Defer() Outcome                    { return Outcome{Kind: OutcomeDefer} }

// Handler executes one persistent timer task inside the player's single-key
// actor loop. Handlers must be idempotent because a crash after Checkpoint and
// before PG Complete will re-run the task under a newer owner_epoch.
type Handler func(ctx life.Context, task Task) (Outcome, error)

// Registry maps timer kinds to their actor-executed handlers.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Handler)}
}

func (r *Registry) Register(kind string, h Handler) {
	if !nonEmptyTrimmed(kind) || h == nil {
		panic("timers: invalid handler registration")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[kind] = h
}

func (r *Registry) Lookup(kind string) (Handler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[kind]
	return h, ok
}

// ExecuteTask runs a single task inside an already-acquired player actor:
// re-reads authoritative state, enforces owner_epoch fencing, invokes handler,
// commits state via ctx.Checkpoint() before updating PG, and applies outcome.
func ExecuteTask(ctx life.Context, store Store, reg *Registry, task Task) error {
	if store == nil || reg == nil || ctx == nil {
		return ErrInvalid
	}
	latest, err := store.Get(ctx, task.UID, task.Kind, task.TaskKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if latest.State != StatePending {
		return nil
	}
	epoch := ctx.OwnerEpoch()
	if latest.OwnerEpoch > epoch {
		return ownership.ErrFenced
	}
	if _, err := store.RecordEpoch(ctx, latest.Key, latest.Version, epoch, ctx.Now()); err != nil {
		if errors.Is(err, ErrCancelled) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
			return nil
		}
		return err
	}
	handler, ok := reg.Lookup(latest.Kind)
	if !ok {
		return ErrInvalid
	}
	outcome, err := handler(ctx, *latest)
	if err != nil {
		return err
	}
	if err := ctx.Checkpoint(); err != nil {
		return err
	}
	now := ctx.Now()
	switch outcome.Kind {
	case OutcomeComplete:
		err = store.Complete(ctx, latest.Key, latest.Version, epoch, now)
	case OutcomeReschedule:
		nextDue := outcome.NextDue
		if nextDue.IsZero() {
			nextDue = now
		}
		err = store.Reschedule(ctx, latest.Key, latest.Version, epoch, nextDue, now)
	case OutcomeDefer:
		return nil
	default:
		return ErrInvalid
	}
	if errors.Is(err, ErrCancelled) || errors.Is(err, ErrConflict) || errors.Is(err, ErrVersionMismatch) {
		return nil
	}
	return err
}

type playerDriverEntry struct {
	wake   chan struct{}
	cancel func()
}

// PlayerDriver runs a single standard time.Timer per resident online player,
// waking strictly at the earliest pending due_at without polling the database.
type PlayerDriver struct {
	store    Store
	registry *Registry
	log      *slog.Logger

	mu      sync.Mutex
	signals map[int64]playerDriverEntry
}

func NewPlayerDriver(store Store, registry *Registry, logger *slog.Logger) *PlayerDriver {
	if logger == nil {
		logger = slog.Default()
	}
	return &PlayerDriver{
		store:    store,
		registry: registry,
		log:      logger,
		signals:  make(map[int64]playerDriverEntry),
	}
}

// Notify wakes a resident player's next-due timer loop so a newly scheduled
// earlier task is picked up immediately.
func (d *PlayerDriver) Notify(uid int64) {
	if d == nil {
		return
	}
	d.mu.Lock()
	ch := d.signals[uid].wake
	d.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Attach starts the per-player next-due timer goroutine bound to ctx.WorkerDone().
// Re-attaching for the same uid cancels the prior driver non-blockingly so calling
// Attach from inside the player actor cannot deadlock.
// It returns a stop function that guarantees the goroutine exits cleanly.
func (d *PlayerDriver) Attach(ctx life.Context) func() { //nolint:gocognit,gocyclo // event-driven next-due timer loop with clean exit
	if d == nil || d.store == nil || d.registry == nil || ctx == nil {
		return func() {}
	}
	uid := ctx.OID()
	wake := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	workerDone := ctx.WorkerDone()

	var closeOnce sync.Once
	cancelStop := func() {
		closeOnce.Do(func() { close(stopCh) })
	}

	d.mu.Lock()
	if prev, ok := d.signals[uid]; ok && prev.cancel != nil {
		prev.cancel()
	}
	d.signals[uid] = playerDriverEntry{wake: wake, cancel: cancelStop}
	d.mu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			d.mu.Lock()
			if d.signals[uid].wake == wake {
				delete(d.signals, uid)
			}
			d.mu.Unlock()
		}()

		rpcCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		watchDone := make(chan struct{})
		defer close(watchDone)
		go func() {
			select {
			case <-workerDone:
				cancel()
			case <-stopCh:
				cancel()
			case <-watchDone:
			}
		}()

		var timer *time.Timer
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()

		for {
			select {
			case <-workerDone:
				return
			case <-stopCh:
				return
			default:
			}

			next, err := d.store.NextDueForPlayer(rpcCtx, uid)
			if err != nil {
				if rpcCtx.Err() != nil {
					return
				}
				d.log.Warn("online timer fetch failed", "err", err)
				if !waitBackoff(time.Second, wake, workerDone, stopCh) {
					return
				}
				continue
			}

			if next == nil {
				select {
				case <-wake:
					continue
				case <-workerDone:
					return
				case <-stopCh:
					return
				}
			}

			delay := time.Until(next.DueAt)
			if delay > 0 {
				if timer == nil {
					timer = time.NewTimer(delay)
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(delay)
				}
				select {
				case <-timer.C:
				case <-wake:
					continue
				case <-workerDone:
					return
				case <-stopCh:
					return
				}
			}

			execDone := make(chan error, 1)
			task := *next
			if err := ctx.EmitEventFunc(func(ec life.Context) error {
				err := ExecuteTask(ec, d.store, d.registry, task)
				execDone <- err
				return err
			}); err != nil {
				return
			}
			select {
			case err := <-execDone:
				if errors.Is(err, ownership.ErrFenced) {
					return
				}
				if err != nil {
					d.log.Warn("online timer task failed", "err", err)
					if !waitBackoff(time.Second, wake, workerDone, stopCh) {
						return
					}
				}
			case <-workerDone:
				return
			case <-stopCh:
				return
			}
		}
	}()

	return func() {
		cancelStop()
		<-done
	}
}

func waitBackoff(d time.Duration, wake <-chan struct{}, workerDone <-chan struct{}, stopCh <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-wake:
		return true
	case <-workerDone:
		return false
	case <-stopCh:
		return false
	}
}

// RunnerConfig controls offline timer polling and execution bounds.
type RunnerConfig struct {
	PollInterval  time.Duration
	LeaseDuration time.Duration
	BatchSize     int
	Concurrency   int
}

func (c *RunnerConfig) applyDefaults() {
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.LeaseDuration <= 0 {
		c.LeaseDuration = 30 * time.Second
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 32
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 4
	}
}

// Runner polls due persistent timers via SKIP LOCKED and executes them through
// Manager.Execute so every entity mutation remains single-key serialized.
type Runner struct {
	store    Store
	mgr      *life.Manager
	node     ownership.Node
	registry *Registry
	cfg      RunnerConfig
	log      *slog.Logger
}

func NewRunner(store Store, mgr *life.Manager, node ownership.Node, registry *Registry, cfg RunnerConfig, logger *slog.Logger) *Runner {
	cfg.applyDefaults()
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		store:    store,
		mgr:      mgr,
		node:     node,
		registry: registry,
		cfg:      cfg,
		log:      logger,
	}
}

// RunOnce claims one batch of due tasks and runs them grouped by UID.
func (r *Runner) RunOnce(ctx context.Context) (int, error) {
	if r == nil || r.store == nil || r.mgr == nil || r.node == nil || r.registry == nil {
		return 0, ErrInvalid
	}
	if !r.node.Valid() {
		return 0, ownership.ErrFenced
	}
	tasks, err := r.store.ClaimDueBatch(ctx, time.Now().UTC(), r.cfg.LeaseDuration, r.cfg.BatchSize)
	if err != nil {
		return 0, err
	}
	if len(tasks) == 0 {
		return 0, nil
	}

	byUID := make(map[int64][]Task)
	var uids []int64
	for _, t := range tasks {
		if _, exists := byUID[t.UID]; !exists {
			uids = append(uids, t.UID)
		}
		byUID[t.UID] = append(byUID[t.UID], t)
	}

	sem := make(chan struct{}, r.cfg.Concurrency)
	var (
		wg      sync.WaitGroup
		errMu   sync.Mutex
		runErr  error
		handled int
	)
	for _, uid := range uids {
		group := byUID[uid]
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errMu.Lock()
				runErr = errors.Join(runErr, ctx.Err())
				errMu.Unlock()
				return
			}
			n, execErr := r.runPlayerGroup(ctx, uid, group)
			errMu.Lock()
			handled += n
			runErr = errors.Join(runErr, execErr)
			errMu.Unlock()
		})
	}
	wg.Wait()
	return handled, runErr
}

func (r *Runner) runPlayerGroup(ctx context.Context, uid int64, group []Task) (int, error) {
	svcCtx := xcontext.AppendToServerContext(
		ctx,
		xcontext.CtxStatus, intrav1.OnlineStatus_ONLINE_STATUS_SVC.String(),
		xcontext.CtxUID, strconv.FormatInt(uid, 10),
		xcontext.CtxOID, strconv.FormatInt(uid, 10),
		xcontext.CtxSID, strconv.FormatInt(r.store.SID(), 10),
	)
	var (
		executed int
		groupErr error
	)
	err := r.mgr.Execute(svcCtx, uid, nil, func(c life.Context) error {
		for _, task := range group {
			if err := ExecuteTask(c, r.store, r.registry, task); err != nil {
				groupErr = errors.Join(groupErr, err)
				if errors.Is(err, ownership.ErrFenced) {
					return err
				}
				continue
			}
			executed++
			if c.HasSession() || c.Err() != nil {
				return nil
			}
		}
		return nil
	})
	return executed, errors.Join(err, groupErr)
}

// Run polls until ctx is cancelled or node is retired.
func (r *Runner) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if !r.node.Valid() {
			return ownership.ErrFenced
		}
		if _, err := r.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.log.Warn("offline timer poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
