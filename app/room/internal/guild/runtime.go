package guild

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	writeTimeout = 2 * time.Second
	stopTimeout  = 10 * time.Second
	idleDelay    = 30 * time.Second
	maxActive    = 4096
	actorDepth   = 64
	guildScope   = "guild"
)

var (
	ErrInvalid  = errors.New("invalid guild request")
	ErrReadBusy = fmt.Errorf("%w: guild read limit reached", actor.ErrBusy)
)

// Store matches *ownership.Store for Mongo-backed production and generalized
// in-memory demo/test stores.
type Store interface {
	Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error)
	Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error
	Release(ctx context.Context, id int64, t ownership.Token, version int64) error
	Valid(ownership.Token) bool
}

var _ Store = (*ownership.Store)(nil)

type address = actor.Address[string, int64]

func guildAddress(id int64) address {
	return address{Scope: guildScope, Kind: "guild", Key: id}
}

// Runtime manages single-key serialized guild activations, shared bindings,
// reliable ownership-fenced persistence, idle release, and shutdown drain.
// Lease liveness for the shared ownership.Node is monitored by Room's Watch.
type Runtime struct {
	store    Store
	node     ownership.Node
	group    *actor.Group[address]
	health   *healthMonitor
	cold     chan struct{}
	stopped  atomic.Bool
	mu       sync.Mutex
	active   map[int64]*activation
	drain    func()
	drainErr error
}

type activation struct {
	id        int64
	token     ownership.Token
	window    ownership.Window
	published atomic.Bool
	retired   atomic.Bool
	readers   atomic.Int32
	refs      int
	idle      *time.Timer
	state     State
}

// Binding represents one authenticated tunnel stream attached to a guild
// activation. Multiple bindings for the same guild share one activation and
// ownership token.
type Binding struct {
	rt     *Runtime
	a      *activation
	uid    int64
	sid    int64
	closed atomic.Bool
}

// New constructs a guild Runtime with an independent actor.Group and Store.
func New(store Store, node ownership.Node) *Runtime {
	r := &Runtime{
		store:  store,
		node:   node,
		group:  actor.New[address](maxActive, actorDepth),
		cold:   make(chan struct{}, 64),
		active: make(map[int64]*activation),
	}
	r.drain = sync.OnceFunc(func() {
		r.drainErr = r.Stop(context.Background())
		if r.drainErr != nil {
			slog.Error("guild drain incomplete", "kind", sli.ClassifyError(r.drainErr))
		}
	})
	return r
}

func (r *Runtime) validActivation(a *activation) bool {
	return a != nil && a.published.Load() && !a.retired.Load() && r.node != nil && r.node.Valid() && r.store != nil && r.store.Valid(a.token)
}

// Bind attaches an authenticated actor (uid, sid) to guild id, acquiring or
// reusing the single resident activation. Non-create binds never insert empty
// documents and treat uncommitted version-0 reservations as ownership.ErrMissing.
func (r *Runtime) Bind(ctx context.Context, id, uid, sid int64, create bool) (*Binding, error) {
	if id <= 0 || uid <= 0 || sid <= 0 {
		return nil, ErrInvalid
	}
	if r == nil || r.store == nil || r.node == nil {
		return nil, ownership.ErrFenced
	}
	if r.stopped.Load() {
		return nil, actor.ErrStopped
	}
	if !r.node.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := r.checkBindHealth(id); err != nil {
		return nil, err
	}
	var a *activation
	err := r.group.Do(ctx, guildAddress(id), func() error {
		var bindErr error
		a, bindErr = r.bindInActor(ctx, id, create)
		return bindErr
	})
	if err != nil {
		return nil, err
	}
	return &Binding{rt: r, a: a, uid: uid, sid: sid}, nil
}

func (r *Runtime) checkBindHealth(id int64) error {
	if r.dependencyHealthy() {
		return nil
	}
	r.mu.Lock()
	existing := r.active[id]
	r.mu.Unlock()
	if existing != nil {
		if existing.retired.Load() {
			return ownership.ErrUnknown
		}
		if !existing.published.Load() {
			if !r.node.Valid() {
				return ownership.ErrFenced
			}
			return ErrDependencyUnavailable
		}
		if !r.validActivation(existing) {
			if existing.retired.Load() {
				return ownership.ErrUnknown
			}
			return ownership.ErrFenced
		}
	}
	return ErrDependencyUnavailable
}

func (r *Runtime) bindInActor(ctx context.Context, id int64, create bool) (*activation, error) {
	if r.stopped.Load() {
		return nil, actor.ErrStopped
	}
	if !r.node.Valid() {
		return nil, ownership.ErrFenced
	}
	r.mu.Lock()
	a := r.active[id]
	r.mu.Unlock()
	if a != nil && a.retired.Load() {
		return nil, ownership.ErrUnknown
	}
	if a != nil && !r.validActivation(a) {
		return nil, r.retire(a, ownership.ErrFenced)
	}
	if !r.dependencyHealthy() {
		return nil, ErrDependencyUnavailable
	}
	if a == nil {
		var acqErr error
		a, acqErr = r.acquire(ctx, id, create)
		if acqErr != nil {
			return nil, acqErr
		}
	} else if a.state.Version == 0 && !create {
		return nil, ownership.ErrMissing
	}
	if !r.validActivation(a) {
		return nil, ownership.ErrFenced
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.cancelIdleLocked()
	a.refs++
	return a, nil
}

func (r *Runtime) acquire(ctx context.Context, id int64, create bool) (*activation, error) {
	select {
	case r.cold <- struct{}{}:
		defer func() { <-r.cold }()
	default:
		return nil, actor.ErrBusy
	}
	r.mu.Lock()
	if len(r.active) >= maxActive {
		r.mu.Unlock()
		return nil, actor.ErrBusy
	}
	a := &activation{id: id}
	r.active[id] = a
	r.mu.Unlock()

	var seed bson.M
	if create {
		seed = bson.M{"version": int64(0), "closed": false}
	}
	acqCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	t, raw, err := r.store.Acquire(acqCtx, id, seed)
	cancel()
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

	s, decErr := decodeGuild(raw, id)
	if decErr != nil {
		if version, ok := rawVersion(raw); ok {
			return nil, r.releaseAfterAcquire(ctx, a, t, version, decErr)
		}
		r.node.Retire()
		a.retired.Store(true)
		return nil, decErr
	}
	if s.Version == 0 && !create {
		// Uncommitted v0 reservation is invisible to non-create binds; release
		// our acquired lease cleanly before reporting ownership.ErrMissing.
		return nil, r.releaseAfterAcquire(ctx, a, t, 0, ownership.ErrMissing)
	}

	a.token, a.state = t, s
	a.published.Store(true)
	if !r.validActivation(a) {
		return nil, r.retire(a, ownership.ErrFenced)
	}
	if err := ctx.Err(); err != nil {
		r.mu.Lock()
		r.startIdleLocked(a)
		r.mu.Unlock()
		return nil, err
	}
	return a, nil
}

func rawVersion(raw bson.Raw) (int64, bool) {
	v := raw.Lookup("version")
	if v.Type != bson.TypeInt64 && v.Type != bson.TypeInt32 {
		return 0, false
	}
	n := v.AsInt64()
	return n, n >= 0
}

func (r *Runtime) releaseAfterAcquire(ctx context.Context, a *activation, t ownership.Token, version int64, cause error) error {
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	relErr := r.store.Release(relCtx, a.id, t, version)
	cancel()
	if relErr != nil {
		if errors.Is(relErr, ownership.ErrFenced) || errors.Is(relErr, ownership.ErrClosed) {
			r.mu.Lock()
			delete(r.active, a.id)
			r.mu.Unlock()
			if errors.Is(cause, ownership.ErrMissing) {
				return relErr
			}
			return errors.Join(cause, relErr)
		}
		r.node.Retire()
		a.retired.Store(true)
		if errors.Is(cause, ownership.ErrMissing) {
			return relErr
		}
		return errors.Join(cause, relErr)
	}
	r.mu.Lock()
	delete(r.active, a.id)
	r.mu.Unlock()
	return cause
}

// Token returns the ownership generation token bound to this stream.
func (b *Binding) Token() ownership.Token {
	if b == nil || b.a == nil {
		return ownership.Token{}
	}
	return b.a.token
}

// Valid reports whether the binding, runtime, node, and ownership token are all active.
func (b *Binding) Valid() bool {
	return b != nil && !b.closed.Load() && b.rt != nil && !b.rt.stopped.Load() && b.rt.validActivation(b.a)
}

// Window returns the activation-shared command deduplication window.
func (b *Binding) Window() *ownership.Window {
	if b == nil || b.a == nil {
		return nil
	}
	return &b.a.window
}

// Close detaches this stream from the shared activation. Closing the final
// binding schedules the idle cooldown release. Close is idempotent.
func (b *Binding) Close() {
	if b == nil || b.rt == nil || b.a == nil {
		return
	}
	if !b.closed.Swap(true) {
		b.rt.unbind(b.a)
	}
}

func (r *Runtime) unbind(a *activation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a.refs--
	if a.refs == 0 && !a.retired.Load() && !r.stopped.Load() {
		r.startIdleLocked(a)
	}
}

func (r *Runtime) startIdleLocked(a *activation) {
	a.cancelIdleLocked()
	var timer *time.Timer
	timer = time.AfterFunc(idleDelay, func() {
		entered := false
		err := r.group.Do(context.Background(), guildAddress(a.id), func() error {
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
			slog.Error("guild idle release failed", "kind", sli.ClassifyError(err))
			return
		}
		r.mu.Lock()
		if a.idle == timer && a.refs == 0 && !r.stopped.Load() {
			timer.Reset(time.Second)
		}
		r.mu.Unlock()
	})
	a.idle = timer
}

func (a *activation) cancelIdleLocked() {
	if a.idle != nil {
		a.idle.Stop()
		a.idle = nil
	}
}

func (a *activation) admitRead() bool {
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

// Execute runs one validated guild command serialized by guild ID.
// Business rejections return an encoded 2-byte reply with nil error.
// Ownership loss, unknown write outcomes, cancellation, and capacity/system
// errors return (nil, err).
func (b *Binding) Execute(ctx context.Context, seq int32, data []byte) ([]byte, error) {
	if b == nil || b.rt == nil || b.a == nil {
		return nil, ownership.ErrFenced
	}
	if b.rt.stopped.Load() {
		return nil, actor.ErrStopped
	}
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetUID, ok := decodeRequest(seq, data)
	if !ok {
		return encodeError(CodeInvalid), nil
	}
	if !b.rt.dependencyHealthy() {
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		return encodeError(CodeUnavailable), nil
	}
	if seq == SeqDetail {
		if !b.a.admitRead() {
			if !b.Valid() {
				return nil, ownership.ErrFenced
			}
			return nil, ErrReadBusy
		}
		defer b.a.readers.Add(-1)
	}

	var reply []byte
	err := b.rt.group.Do(ctx, guildAddress(b.a.id), func() error {
		var execErr error
		reply, execErr = b.executeLocked(ctx, seq, targetUID)
		return execErr
	})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

func (b *Binding) executeLocked(ctx context.Context, seq int32, targetUID int64) ([]byte, error) {
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := b.a.state
	if s.Closed {
		return nil, b.rt.retire(b.a, ownership.ErrClosed)
	}
	if !b.rt.dependencyHealthy() {
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		return encodeError(CodeUnavailable), nil
	}
	if s.Version == 0 && seq != SeqCreate {
		return encodeError(CodeNotFound), nil
	}

	next, changed, code := b.applyCommand(s, seq, targetUID)
	if code != CodeOK {
		return encodeError(code), nil
	}
	if changed {
		// Finish an admitted durable write even if the requesting stream cancels mid-write.
		if err := b.rt.commit(context.WithoutCancel(ctx), b.a, next); err != nil {
			return nil, err
		}
	}
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	return encodeOK(b.a.state, b.uid), nil
}

func (b *Binding) applyCommand(s State, seq int32, targetUID int64) (State, bool, byte) {
	switch seq {
	case SeqCreate:
		return s.applyCreate(b.uid, b.sid)
	case SeqApply:
		return s.applyApply(b.uid, b.sid)
	case SeqApprove:
		return s.applyApprove(b.uid, targetUID)
	case SeqDetail:
		return State{}, false, CodeOK
	default:
		return State{}, false, CodeInvalid
	}
}

func (r *Runtime) commit(ctx context.Context, a *activation, next State) error {
	if !r.validActivation(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	err := r.store.Save(writeCtx, a.id, a.token, a.state.Version, toSaveSet(next))
	cancel()
	if err != nil {
		return r.retire(a, err)
	}
	if !r.validActivation(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	next.Version = a.state.Version + 1
	a.state = next
	return nil
}

func (r *Runtime) retire(a *activation, err error) error {
	a.retired.Store(true)
	a.state = State{}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.cancelIdleLocked()
	// Keep ambiguous/unknown outcomes pinned so this boot never blindly replays
	// or re-acquires the key. Fenced/closed/clean releases evict the cache entry.
	resolved := err == nil || errors.Is(err, ownership.ErrFenced) || errors.Is(err, ownership.ErrClosed)
	if resolved && r.active[a.id] == a {
		delete(r.active, a.id)
	}
	return err
}

func (r *Runtime) unload(ctx context.Context, a *activation) error {
	if a.retired.Load() {
		return ownership.ErrUnknown
	}
	if !r.validActivation(a) {
		return r.retire(a, ownership.ErrFenced)
	}
	relCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	err := r.store.Release(relCtx, a.id, a.token, a.state.Version)
	cancel()
	return r.retire(a, err)
}

// Drain stops admission once and releases all resident activations.
func (r *Runtime) Drain() {
	if r == nil {
		return
	}
	r.drain()
}

// DrainResult waits for Drain and returns any unload/release errors.
func (r *Runtime) DrainResult() error {
	if r == nil {
		return nil
	}
	r.Drain()
	return r.drainErr
}

// Stop closes admission, waits for admitted actor work, and releases all active
// guild ownership leases within the shutdown budget.
func (r *Runtime) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.stopped.Store(true)
	r.health.cancelLoop()
	r.group.Stop()
	stopCtx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()

	r.mu.Lock()
	pending := make([]*activation, 0, len(r.active))
	for _, a := range r.active {
		a.cancelIdleLocked()
		pending = append(pending, a)
	}
	r.mu.Unlock()

	var result error
	for _, a := range pending {
		if err := r.unload(stopCtx, a); err != nil {
			result = errors.Join(result, err)
		}
	}
	if err := r.health.wait(stopCtx); err != nil {
		result = errors.Join(result, err)
	}
	return result
}
