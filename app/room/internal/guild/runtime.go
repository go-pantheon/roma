package guild

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/activation"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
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

type guildSlot = activation.Slot[State]

// Runtime manages single-key serialized guild activations, shared bindings,
// reliable ownership-fenced persistence, idle release, and shutdown drain via
// the shared generic activation.Host.
type Runtime struct {
	store        Store
	node         ownership.Node
	host         *activation.Host[State]
	health       *healthMonitor
	dirMu        sync.RWMutex
	directory    Directory
	authReader   func(ctx context.Context, id int64) (State, error)
	downlink     DownlinkPublisher
	applicantTTL time.Duration
	writeV1      atomic.Bool
	drain        func()
	drainErr     error
}

// SetWriteV1 enables or disables stage-1 rolling-upgrade mode (write v1 BSON,
// reject v2 mutations, lazily read v2 documents).
func (r *Runtime) SetWriteV1(v bool) {
	if r != nil {
		r.writeV1.Store(v)
	}
}

// SetApplicantTTL configures the TTL applied to newly created v2 applications.
func (r *Runtime) SetApplicantTTL(d time.Duration) {
	if r == nil {
		return
	}
	r.dirMu.Lock()
	r.applicantTTL = d
	r.dirMu.Unlock()
}

func (r *Runtime) getApplicantTTL() time.Duration {
	r.dirMu.RLock()
	d := r.applicantTTL
	r.dirMu.RUnlock()
	if d <= 0 {
		return defaultApplicantTTL
	}
	return d
}

// SweepExpiredApplicants acquires/reuses guildID inside its single-key actor,
// removes any applicants whose ExpireAt <= now, and CAS-commits if changed.
func (r *Runtime) SweepExpiredApplicants(ctx context.Context, guildID int64, now int64) (int, error) {
	if r == nil || guildID <= 0 {
		return 0, ErrInvalid
	}
	var removed int
	err := r.host.Do(ctx, guildID, func() error {
		slot := r.host.Lookup(guildID)
		if slot == nil {
			var err error
			slot, err = r.acquire(ctx, guildID, false)
			if err != nil {
				return err
			}
			defer r.host.StartIdle(slot)
		}
		if !r.validActivation(slot) {
			return ownership.ErrFenced
		}
		next := slot.State.clone()
		before := len(next.Applicants)
		if !next.pruneExpiredApplicants(now) {
			return nil
		}
		removed = before - len(next.Applicants)
		return r.commit(context.WithoutCancel(ctx), slot, next)
	})
	return removed, err
}

// SweepActiveExpiredApplicants sweeps expired applicants across all currently
// resident guilds without cold-loading idle guilds.
func (r *Runtime) SweepActiveExpiredApplicants(ctx context.Context, now int64) (int, error) {
	if r == nil || r.host == nil {
		return 0, nil
	}
	var (
		total int
		errs  []error
	)
	for _, id := range r.host.ActiveIDs() {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		n, err := r.SweepExpiredApplicants(ctx, id, now)
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// Binding represents one authenticated tunnel stream attached to a guild
// activation. Multiple bindings for the same guild share one activation and
// ownership token.
type Binding struct {
	rt     *Runtime
	a      *guildSlot
	uid    int64
	sid    int64
	closed atomic.Bool
}

// New constructs a guild Runtime backed by activation.Host[State].
func New(store Store, node ownership.Node) *Runtime {
	r := &Runtime{
		store: store,
		node:  node,
	}
	r.host = activation.New(activation.Config{
		Scope:        guildScope,
		Kind:         "guild",
		MaxActive:    maxActive,
		ActorDepth:   actorDepth,
		ColdLimit:    64,
		WriteTimeout: writeTimeout,
		StopTimeout:  stopTimeout,
		IdleDelay:    idleDelay,
	}, activation.Hooks[State]{
		Validate: func(s *guildSlot) bool {
			return r.node != nil && r.node.Valid() && r.store != nil && r.store.Valid(s.Token)
		},
		Release: func(ctx context.Context, s *guildSlot) error {
			return r.store.Release(ctx, s.ID, s.Token, s.State.Version)
		},
		OnRetire: func(s *guildSlot, _ error) {
			s.State = State{}
		},
		OnIdleError: func(_ int64, err error) {
			slog.Error("guild idle release failed", "kind", sli.ClassifyError(err))
		},
	})
	r.drain = sync.OnceFunc(func() {
		r.drainErr = r.Stop(context.Background())
		if r.drainErr != nil {
			slog.Error("guild drain incomplete", "kind", sli.ClassifyError(r.drainErr))
		}
	})
	return r
}

func (r *Runtime) validActivation(a *guildSlot) bool {
	return r != nil && r.host != nil && r.host.Valid(a)
}

// Bind attaches an authenticated actor (uid, sid) to guild id, acquiring or
// reusing the single resident activation.
func (r *Runtime) Bind(ctx context.Context, id, uid, sid int64, create bool) (*Binding, error) {
	if id <= 0 || uid <= 0 || sid <= 0 {
		return nil, ErrInvalid
	}
	if r == nil || r.store == nil || r.node == nil {
		return nil, ownership.ErrFenced
	}
	if r.host.Stopped() {
		return nil, actor.ErrStopped
	}
	if !r.node.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := r.checkBindHealth(id); err != nil {
		return nil, err
	}
	var a *guildSlot
	err := r.host.Do(ctx, id, func() error {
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
	existing := r.host.Lookup(id)
	if existing != nil {
		if existing.Retired.Load() {
			return ownership.ErrUnknown
		}
		if !existing.Published.Load() {
			if !r.node.Valid() {
				return ownership.ErrFenced
			}
			return ErrDependencyUnavailable
		}
		if !r.validActivation(existing) {
			if existing.Retired.Load() {
				return ownership.ErrUnknown
			}
			return ownership.ErrFenced
		}
	}
	return ErrDependencyUnavailable
}

func (r *Runtime) bindInActor(ctx context.Context, id int64, create bool) (*guildSlot, error) {
	if r.host.Stopped() {
		return nil, actor.ErrStopped
	}
	if !r.node.Valid() {
		return nil, ownership.ErrFenced
	}
	a := r.host.Lookup(id)
	if a != nil && a.Retired.Load() {
		return nil, ownership.ErrUnknown
	}
	if a != nil && !r.validActivation(a) {
		return nil, r.host.Retire(a, ownership.ErrFenced)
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
	} else if a.State.Version == 0 && !create {
		return nil, ownership.ErrMissing
	}
	if !r.validActivation(a) {
		return nil, ownership.ErrFenced
	}
	r.host.Attach(a)
	return a, nil
}

func (r *Runtime) acquire(ctx context.Context, id int64, create bool) (*guildSlot, error) {
	if !r.host.TryAcquireCold() {
		return nil, actor.ErrBusy
	}
	defer r.host.ReleaseCold()

	a, ok := r.host.ReserveSlot(id)
	if !ok {
		return nil, actor.ErrBusy
	}

	var seed bson.M
	if create {
		seed = bson.M{"version": int64(0), "closed": false}
	}
	acqCtx, cancel := context.WithTimeout(ctx, r.host.WriteTimeout())
	t, raw, err := r.store.Acquire(acqCtx, id, seed)
	cancel()
	if err != nil {
		if errors.Is(err, ownership.ErrUnknown) {
			r.host.PinRetired(a)
		} else {
			r.host.DeleteSlot(a)
		}
		return nil, err
	}

	s, decErr := decodeGuild(raw, id)
	if decErr != nil {
		if version, ok := rawVersion(raw); ok {
			return nil, r.releaseAfterAcquire(ctx, a, t, version, decErr)
		}
		r.node.Retire()
		r.host.PinRetired(a)
		return nil, decErr
	}
	if s.Version == 0 && !create {
		return nil, r.releaseAfterAcquire(ctx, a, t, 0, ownership.ErrMissing)
	}

	a.Token, a.State = t, s
	a.Published.Store(true)
	if !r.validActivation(a) {
		return nil, r.host.Retire(a, ownership.ErrFenced)
	}
	if err := ctx.Err(); err != nil {
		r.host.StartIdle(a)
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

func (r *Runtime) releaseAfterAcquire(ctx context.Context, a *guildSlot, t ownership.Token, version int64, cause error) error {
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.host.WriteTimeout())
	relErr := r.store.Release(relCtx, a.ID, t, version)
	cancel()
	if relErr != nil {
		if errors.Is(relErr, ownership.ErrFenced) || errors.Is(relErr, ownership.ErrClosed) {
			r.host.DeleteSlot(a)
			if errors.Is(cause, ownership.ErrMissing) {
				return relErr
			}
			return errors.Join(cause, relErr)
		}
		r.node.Retire()
		r.host.PinRetired(a)
		if errors.Is(cause, ownership.ErrMissing) {
			return relErr
		}
		return errors.Join(cause, relErr)
	}
	r.host.DeleteSlot(a)
	return cause
}

// Token returns the ownership generation token bound to this stream.
func (b *Binding) Token() ownership.Token {
	if b == nil || b.a == nil {
		return ownership.Token{}
	}
	return b.a.Token
}

// Valid reports whether the binding, runtime, node, and ownership token are all active.
func (b *Binding) Valid() bool {
	return b != nil && !b.closed.Load() && b.rt != nil && !b.rt.host.Stopped() && b.rt.validActivation(b.a)
}

// Window returns the activation-shared command deduplication window.
func (b *Binding) Window() *ownership.Window {
	if b == nil || b.a == nil {
		return nil
	}
	return &b.a.Window
}

// Close detaches this stream from the shared activation. Close is idempotent.
func (b *Binding) Close() {
	if b == nil || b.rt == nil || b.a == nil {
		return
	}
	if !b.closed.Swap(true) {
		b.rt.host.Unbind(b.a)
	}
}

// Execute runs one validated v1 or v2 guild command serialized by guild ID.
func (b *Binding) Execute(ctx context.Context, seq int32, data []byte) ([]byte, error) {
	if b == nil || b.rt == nil || b.a == nil {
		return nil, ownership.ErrFenced
	}
	if b.rt.host.Stopped() {
		return nil, actor.ErrStopped
	}
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	isV2 := IsV2Seq(seq)
	errReply := func(code byte) []byte {
		if isV2 {
			return encodeV2Error(code)
		}
		return encodeError(code)
	}

	var targetUID int64
	if !isV2 {
		var ok bool
		targetUID, ok = decodeRequest(seq, data)
		if !ok {
			return encodeError(CodeInvalid), nil
		}
	}
	if !b.rt.dependencyHealthy() {
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		return errReply(CodeUnavailable), nil
	}
	if seq == SeqDetail || seq == SeqV2Detail || seq == SeqV2ListMessages {
		if !b.a.Admit(b.rt.host.MaxReaders()) {
			if !b.Valid() {
				return nil, ownership.ErrFenced
			}
			return nil, ErrReadBusy
		}
		defer b.a.Release()
	}

	var reply []byte
	err := b.rt.host.Do(ctx, b.a.ID, func() error {
		var execErr error
		if isV2 {
			reply, execErr = b.executeV2Locked(ctx, seq, data)
		} else {
			reply, execErr = b.executeLocked(ctx, seq, targetUID)
		}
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
	s := b.a.State
	if s.Closed {
		return nil, b.rt.host.Retire(b.a, ownership.ErrClosed)
	}
	if !b.rt.dependencyHealthy() {
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		return encodeError(CodeUnavailable), nil
	}
	if b.rt.writeV1.Load() && seq != SeqDetail && s.SchemaVersion >= SchemaVersionV2 {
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
		if err := b.rt.commit(context.WithoutCancel(ctx), b.a, next); err != nil {
			return nil, err
		}
	}
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	return encodeOK(b.a.State, b.uid), nil
}

func (b *Binding) executeV2Locked(ctx context.Context, seq int32, data []byte) ([]byte, error) { //nolint:gocognit // v2 dispatch, rolling write-v1 guard, and downlink emission
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := b.a.State
	if s.Closed {
		return nil, b.rt.host.Retire(b.a, ownership.ErrClosed)
	}
	if !b.rt.dependencyHealthy() {
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		return encodeV2Error(CodeUnavailable), nil
	}
	if b.rt.writeV1.Load() && seq != SeqV2Detail && seq != SeqV2ListMessages {
		return encodeV2Error(CodeUnavailable), nil
	}
	if s.Version == 0 && seq != SeqV2Create {
		return encodeV2Error(CodeNotFound), nil
	}

	now := time.Now().Unix()
	if seq == SeqV2ListMessages {
		var req climsg.CSGuildListMessages
		if err := proto.Unmarshal(data, &req); err != nil {
			raw, _ := proto.Marshal(&climsg.SCGuildMessagesReply{Code: climsg.GuildCode_GUILD_CODE_INVALID})
			return raw, nil
		}
		return encodeV2MessagesReply(s, b.uid, req.AfterId, req.Limit), nil
	}
	if seq == SeqV2PostMessage {
		var req climsg.CSGuildPostMessage
		if err := proto.Unmarshal(data, &req); err != nil {
			raw, _ := proto.Marshal(&climsg.SCGuildMessagesReply{Code: climsg.GuildCode_GUILD_CODE_INVALID})
			return raw, nil
		}
		next, msg, changed, code := s.applyPostMessage(b.uid, b.sid, req.Content, now)
		if code != CodeOK {
			raw, _ := proto.Marshal(&climsg.SCGuildMessagesReply{Code: climsg.GuildCode(code)})
			return raw, nil
		}
		if changed {
			next = next.upgradeToV2()
			if err := b.rt.commit(context.WithoutCancel(ctx), b.a, next); err != nil {
				return nil, err
			}
		}
		if !b.Valid() {
			return nil, ownership.ErrFenced
		}
		payload, _ := proto.Marshal(&climsg.SCGuildMessagesReply{
			Code:    climsg.GuildCode_GUILD_CODE_OK,
			Version: b.a.State.Version,
			Messages: []*climsg.GuildMessage{{
				Id:        msg.ID,
				SenderUid: msg.SenderUID,
				SenderSid: msg.SenderSID,
				Content:   msg.Content,
				CreatedAt: msg.CreatedAt,
			}},
		})
		b.rt.emitGuildMessageEvent(ctx, b.a, payload)
		return payload, nil
	}

	next, changed, code := b.applyCommandV2(s, seq, data, now)
	if code != CodeOK {
		return encodeV2Error(code), nil
	}
	if changed {
		next = next.upgradeToV2()
		if err := b.rt.commit(context.WithoutCancel(ctx), b.a, next); err != nil {
			return nil, err
		}
	}
	if !b.Valid() {
		return nil, ownership.ErrFenced
	}
	if b.a.State.Closed {
		reply := encodeV2Reply(b.a.State, b.uid, now)
		_ = b.rt.host.Retire(b.a, ownership.ErrClosed)
		return reply, nil
	}
	return encodeV2Reply(b.a.State, b.uid, now), nil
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

func (r *Runtime) commit(ctx context.Context, a *guildSlot, next State) error {
	if !r.validActivation(a) {
		return r.host.Retire(a, ownership.ErrFenced)
	}
	writeCtx, cancel := context.WithTimeout(ctx, r.host.WriteTimeout())
	err := r.store.Save(writeCtx, a.ID, a.Token, a.State.Version, toSaveSetForMode(next, r.writeV1.Load()))
	cancel()
	if err != nil {
		return r.host.Retire(a, err)
	}
	if !r.validActivation(a) {
		return r.host.Retire(a, ownership.ErrFenced)
	}
	next.Version = a.State.Version + 1
	a.State = next
	r.syncDirectory(ctx, next)
	return nil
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
	r.health.cancelLoop()
	result := r.host.Stop(ctx)
	stopCtx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	if err := r.health.wait(stopCtx); err != nil {
		result = errors.Join(result, err)
	}
	return result
}
