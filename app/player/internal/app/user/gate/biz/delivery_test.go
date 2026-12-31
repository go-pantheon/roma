package biz

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	herobiz "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/biz"
	herodo "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	plunderdo "github.com/go-pantheon/roma/app/player/internal/app/plunder/gate/domain"
	storagebiz "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
)

var loadDeliveryGamedataOnce sync.Once

func ensureDeliveryGamedata(t *testing.T) {
	t.Helper()
	loadDeliveryGamedataOnce.Do(func() {
		dir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "..", "..", "gen", "gamedata", "json"))
		if err != nil {
			panic(err)
		}
		gamedata.Load(dir)
	})
}

type memoryUserRepo struct {
	mu              sync.Mutex
	doc             bson.Raw
	token           ownership.Token
	version         int64
	released        bool
	saves           int
	failNextSave    error
	loseReplyOnSave bool
}

func newMemoryUserRepo(t *testing.T, uid int64, initUser func(*userobj.User)) *memoryUserRepo {
	t.Helper()
	user := userobj.NewUser(uid)
	user.SID = 5
	user.Version = 1
	user.Status().ClientIP = "192.0.2.1"
	user.Status().NextDailyResetAt = time.Now().Add(time.Hour)
	if initUser != nil {
		initUser(user)
	}
	set, err := core.EncodePlayerSnapshot(user, new(dbv1.UserProto))
	require.NoError(t, err)
	set["id"] = uid
	set["version"] = int64(1)
	raw, err := bson.Marshal(set)
	require.NoError(t, err)
	return &memoryUserRepo{
		doc:     raw,
		version: 1,
		token:   ownership.Token{Epoch: 1, BootID: "boot-1", ActivationID: "act-1"},
	}
}

func (r *memoryUserRepo) Acquire(_ context.Context, _ int64, _ bson.M) (ownership.Token, bson.Raw, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.released = false
	out := append(bson.Raw(nil), r.doc...)
	return r.token, out, nil
}

func (r *memoryUserRepo) Valid(token ownership.Token) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.released && r.token == token
}

func (r *memoryUserRepo) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released || r.token != token || version != r.version {
		return ownership.ErrFenced
	}
	if r.failNextSave != nil {
		err := r.failNextSave
		r.failNextSave = nil
		return err
	}
	next := make(bson.M, len(set)+2)
	maps.Copy(next, set)
	next["id"] = id
	next["version"] = r.version + 1
	raw, err := bson.Marshal(next)
	if err != nil {
		return err
	}
	r.doc = raw
	r.version++
	r.saves++
	if r.loseReplyOnSave {
		r.loseReplyOnSave = false
		return context.DeadlineExceeded
	}
	return nil
}

func (r *memoryUserRepo) Release(_ context.Context, _ int64, token ownership.Token, version int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released || r.token != token || version != r.version {
		return ownership.ErrFenced
	}
	r.released = true
	return nil
}

func (r *memoryUserRepo) switchOwner(epoch int64, bootID, activationID string) { //nolint:unparam // explicit owner epoch keeps failover tests readable
	r.mu.Lock()
	defer r.mu.Unlock()
	r.token = ownership.Token{Epoch: epoch, BootID: bootID, ActivationID: activationID}
	r.released = false
}

func (r *memoryUserRepo) saveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.saves
}

type memoryDeliveryRow struct {
	order settlement.Delivery
	proof *settlement.DeliveryProof
}

type memoryDeliveryStore struct {
	mu            sync.Mutex
	scope         string
	rows          []*memoryDeliveryRow
	getCalls      int
	ackCalls      int
	nextCalls     int
	ackErr        error
	ackThenFail   bool
	conflictProof *settlement.DeliveryProof
	replayOrder   *settlement.Delivery
	onGet         func()
}

func newMemoryDeliveryStore(scope string, orders ...settlement.Delivery) *memoryDeliveryStore {
	s := &memoryDeliveryStore{scope: scope}
	for _, o := range orders {
		s.rows = append(s.rows, &memoryDeliveryRow{order: cloneDeliveryVal(o)})
	}
	return s
}

func (s *memoryDeliveryStore) Scope() string { return s.scope }

func (s *memoryDeliveryStore) NextPending(_ context.Context, uid int64) (*settlement.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCalls++
	if s.replayOrder != nil {
		return cloneDelivery(s.replayOrder), nil
	}
	for _, row := range s.rows {
		if row.order.UID == uid && row.proof == nil {
			return cloneDelivery(&row.order), nil
		}
	}
	return nil, nil
}

func (s *memoryDeliveryStore) Get(ctx context.Context, order settlement.Delivery) (*settlement.DeliveryProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.getCalls++
	hook := s.onGet
	var (
		res *settlement.DeliveryProof
		err error
	)
	if s.conflictProof != nil {
		p := cloneDeliveryProof(*s.conflictProof)
		res = &p
	} else {
		found := false
		for _, row := range s.rows {
			if sameDeliveryKey(row.order, order) {
				found = true
				if !reflect.DeepEqual(row.order, order) {
					err = settlement.ErrConflict
				} else if row.proof != nil {
					p := cloneDeliveryProof(*row.proof)
					res = &p
				}
				break
			}
		}
		if !found {
			err = settlement.ErrNotFound
		}
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return res, err
}

func (s *memoryDeliveryStore) Ack(_ context.Context, proof settlement.DeliveryProof) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ackCalls++
	if s.ackErr != nil {
		err := s.ackErr
		s.ackErr = nil
		return err
	}
	for _, row := range s.rows {
		if sameDeliveryKey(row.order, proof.Order) {
			if !reflect.DeepEqual(row.order, proof.Order) {
				return settlement.ErrConflict
			}
			if row.proof != nil {
				if reflect.DeepEqual(*row.proof, proof) {
					return nil
				}
				return settlement.ErrConflict
			}
			p := cloneDeliveryProof(proof)
			row.proof = &p
			if s.ackThenFail {
				s.ackThenFail = false
				return context.DeadlineExceeded
			}
			return nil
		}
	}
	return settlement.ErrNotFound
}

func (s *memoryDeliveryStore) isAcked(transID string) (*settlement.DeliveryProof, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.order.TransID == transID && row.proof != nil {
			p := cloneDeliveryProof(*row.proof)
			return &p, true
		}
	}
	return nil, false
}

func (s *memoryDeliveryStore) callCounts() (gets, acks, nexts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getCalls, s.ackCalls, s.nextCalls
}

type probeMemoryDeliveryStore struct {
	*memoryDeliveryStore
	probeCalls int
	probeErr   error
	onProbe    func()
}

var _ settlement.PendingProbe = (*probeMemoryDeliveryStore)(nil)

func newProbeMemoryDeliveryStore(scope string, orders ...settlement.Delivery) *probeMemoryDeliveryStore {
	return &probeMemoryDeliveryStore{
		memoryDeliveryStore: newMemoryDeliveryStore(scope, orders...),
	}
}

func (s *probeMemoryDeliveryStore) HasPending(ctx context.Context, uid int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if uid <= 0 {
		return false, settlement.ErrInvalid
	}
	s.mu.Lock()
	s.probeCalls++
	err := s.probeErr
	hook := s.onProbe
	hasPending := false
	if err == nil {
		if s.replayOrder != nil && s.replayOrder.UID == uid {
			hasPending = true
		} else {
			for _, row := range s.rows {
				if row.order.UID == uid && row.proof == nil {
					hasPending = true
					break
				}
			}
		}
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return false, err
	}
	return hasPending, nil
}

func (s *probeMemoryDeliveryStore) probeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probeCalls
}

type pushRecorder struct {
	mu     sync.Mutex
	pushes int
}

func (p *pushRecorder) Push(_ int32, _ int32, _ int64, _ proto.Message) error {
	p.mu.Lock()
	p.pushes++
	p.mu.Unlock()
	return nil
}

func (p *pushRecorder) Reply(xnet.TunnelMessage) error { return nil }

func (p *pushRecorder) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pushes
}

type deliveryTestContext struct {
	core.Context
	bg        context.Context
	user      *userobj.User
	now       time.Time
	changed   int
	immediate int
}

func newDeliveryTestContext(bg context.Context, uid int64) *deliveryTestContext {
	return &deliveryTestContext{
		bg:   bg,
		user: userobj.NewUser(uid),
		now:  time.Now(),
	}
}

func (c *deliveryTestContext) Deadline() (time.Time, bool) { return c.bg.Deadline() }
func (c *deliveryTestContext) Done() <-chan struct{}       { return c.bg.Done() }
func (c *deliveryTestContext) Err() error                  { return c.bg.Err() }
func (c *deliveryTestContext) Value(key any) any           { return c.bg.Value(key) }
func (c *deliveryTestContext) User() *userobj.User         { return c.user }
func (c *deliveryTestContext) Now() time.Time              { return c.now }
func (c *deliveryTestContext) Changed(...life.ModuleKey)   { c.changed++ }
func (c *deliveryTestContext) ChangedImmediately(...life.ModuleKey) {
	c.changed++
	c.immediate++
}

func testDeliveryOrder(scope, transID string, uid, seq, product, cents int64, prize map[int64]uint64) settlement.Delivery {
	return settlement.Delivery{
		Scope:   scope,
		Store:   "apple",
		TransID: transID,
		UID:     uid,
		Seq:     seq,
		Product: product,
		Cents:   cents,
		Prize:   maps.Clone(prize),
	}
}

func TestNewDeliveryStoreEnvAndScope(t *testing.T) {
	label := &conf.Label{Profile: "DEV", Color: "local"}
	data := &conf.Data{Mongo: &conf.Data_Mongo{Database: "roma_player"}}

	t.Setenv(settlement.DeliveryEnv, "")
	require.NoError(t, os.Unsetenv(settlement.DeliveryEnv))
	store, err := NewDeliveryStore(label, data, nil)
	require.NoError(t, err)
	require.Nil(t, store)

	t.Setenv(settlement.DeliveryEnv, "0")
	store, err = NewDeliveryStore(label, data, nil)
	require.NoError(t, err)
	require.Nil(t, store)

	for _, bad := range []string{"", "true", "2", " 1"} {
		t.Setenv(settlement.DeliveryEnv, bad)
		store, err = NewDeliveryStore(label, data, nil)
		require.ErrorIs(t, err, settlement.ErrInvalid)
		require.Nil(t, store)
	}

	t.Setenv(settlement.DeliveryEnv, "1")
	store, err = NewDeliveryStore(&conf.Label{Profile: "", Color: "local"}, data, nil)
	require.ErrorIs(t, err, settlement.ErrInvalid)
	require.Nil(t, store)

	store, err = NewDeliveryStore(label, &conf.Data{Mongo: &conf.Data_Mongo{Database: ""}}, nil)
	require.ErrorIs(t, err, settlement.ErrInvalid)
	require.Nil(t, store)

	store, err = NewDeliveryStore(label, data, nil)
	require.ErrorIs(t, err, settlement.ErrInvalid)
	require.Nil(t, store)
}

func TestLoginBuildsReplyBeforeSilentDeliveryAndDelayedVisibility(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	// Verify the three bundled recharge tiers all grant positive inventory items.
	for _, id := range []int64{1, 2, 3} {
		prod := gamedata.GetRechargeProductData(id)
		require.NotNil(t, prod)
		require.NotEmpty(t, prod.Prize)
		for itemID, amt := range prod.Prize {
			require.NotNil(t, gamedata.GetResourceItemData(itemID))
			require.Positive(t, amt)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		// Include item 4 (hero piece) alongside tier-1 item 1 to prove delivery stays
		// silent and never triggers hero auto-unlock or pushes before persistence.
		order := testDeliveryOrder(scope, "tx-login-1", 17, 1, 1, 99, map[int64]uint64{1: 1000, 4: 500})
		store := newMemoryDeliveryStore(scope, order)

		node := new(loginNode)
		repo := newMemoryUserRepo(t, 17, nil)
		users := domain.NewUserDomain(repo)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()

		storageDo := storagedo.NewStorageDomain(slog.Default())
		_ = herobiz.NewHeroUseCase(mgr, slog.Default(), herodo.NewHeroDomain(slog.Default()), storageDo)
		_ = storagebiz.NewStorageUseCase(mgr, slog.Default(), storageDo, plunderdo.NewPlunderDomain(slog.Default()))
		uc := ProvideUserUseCase(mgr, users, storageDo, slog.Default(), store)

		pushes := new(pushRecorder)
		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session, err := mgr.Connect(ctx, 17, pushes)
		require.NoError(t, err)

		var sc *climsg.SCLogin
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			sc, err = uc.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		// SCLogin was encoded before silent delivery (delayed visibility) and emitted zero pushes.
		require.NotNil(t, sc)
		require.Zero(t, sc.User.Storage.Items[1])
		require.Zero(t, sc.User.Storage.Items[4])
		require.Zero(t, pushes.count())
		require.Equal(t, 1, repo.saveCount())

		// Turn 1 must NOT ack PG yet.
		_, acked := store.isAcked("tx-login-1")
		require.False(t, acked)

		// Turn 2 (1s later): second-tick tail confirms the durable proof and acks PG.
		time.Sleep(time.Second)
		synctest.Wait()

		proof, acked := store.isAcked("tx-login-1")
		require.True(t, acked)
		require.Equal(t, int64(2), proof.Version)
		require.Equal(t, int64(1), proof.Epoch)
		require.Equal(t, "boot-1", proof.BootID)
		require.Equal(t, "act-1", proof.ActivationID)
		require.Equal(t, order, proof.Order)
		require.Zero(t, pushes.count())

		// Re-login sees the persisted balance exactly once (no double grant).
		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))

		mgr2, stop2 := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop2()
		storageDo2 := storagedo.NewStorageDomain(slog.Default())
		uc2 := ProvideUserUseCase(mgr2, users, storageDo2, slog.Default(), store)
		session2, err := mgr2.Connect(ctx, 17, pushes)
		require.NoError(t, err)
		var sc2 *climsg.SCLogin
		require.NoError(t, session2.Call(func(c life.Context, _ *ownership.Window) error {
			sc2, err = uc2.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		require.Equal(t, uint64(1000), sc2.User.Storage.Items[1])
		require.Equal(t, uint64(500), sc2.User.Storage.Items[4])
		session2.Close()
		require.NoError(t, mgr2.Stop(t.Context()))
	})
}

func TestOnlinePeriodicDeliveryRunsAfterStorageRecovery(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		o1 := testDeliveryOrder(scope, "tx-online-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
		o2 := testDeliveryOrder(scope, "tx-online-2", 17, 2, 2, 999, map[int64]uint64{1: 12000})
		store := newMemoryDeliveryStore(scope)

		node := new(loginNode)
		repo := newMemoryUserRepo(t, 17, func(u *userobj.User) {
			steak := gamedata.GetResourceItemData(3)
			require.NotNil(t, steak)
			require.NoError(t, u.Storage().AddItemAt(steak, 10, time.Now().Add(-30*time.Second)))
		})
		users := domain.NewUserDomain(repo)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()

		storageDo := storagedo.NewStorageDomain(slog.Default())
		// Register UserUseCase BEFORE StorageUseCase to verify SecondTickTail runs last.
		uc := ProvideUserUseCase(mgr, users, storageDo, slog.Default(), store)
		_ = storagebiz.NewStorageUseCase(mgr, slog.Default(), storageDo, plunderdo.NewPlunderDomain(slog.Default()))

		var observedItem1OnRecovery atomic.Uint64
		mgr.RegisterEvent(core.EventStorageItemUpdated, func(wctx core.Context, _ *life.EventArg) error {
			if item := wctx.User().Storage().Items[1]; item != nil {
				observedItem1OnRecovery.Store(item.Amount())
			}
			return nil
		})

		pushes := new(pushRecorder)
		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session, err := mgr.Connect(ctx, 17, pushes)
		require.NoError(t, err)
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))

		// Enqueue two orders while online, then advance by 1s ticks.
		store.mu.Lock()
		store.rows = append(store.rows, &memoryDeliveryRow{order: o1}, &memoryDeliveryRow{order: o2})
		store.mu.Unlock()

		// Tick 1: recovery runs first, then delivery grants o1 silently + CAS saves (no ack yet).
		time.Sleep(time.Second)
		synctest.Wait()
		_, acked1 := store.isAcked("tx-online-1")
		_, acked2 := store.isAcked("tx-online-2")
		require.False(t, acked1)
		require.False(t, acked2)
		require.Zero(t, observedItem1OnRecovery.Load())

		// Tick 2: acks o1, grants o2 silently + CAS saves (o2 not acked yet).
		time.Sleep(time.Second)
		synctest.Wait()
		_, acked1 = store.isAcked("tx-online-1")
		_, acked2 = store.isAcked("tx-online-2")
		require.True(t, acked1)
		require.False(t, acked2)

		// Tick 3: acks o2.
		time.Sleep(time.Second)
		synctest.Wait()
		_, acked2 = store.isAcked("tx-online-2")
		require.True(t, acked2)

		var finalBalance uint64
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			finalBalance = c.(core.Context).User().Storage().Items[1].Amount()
			return nil
		}))
		require.Equal(t, uint64(13000), finalBalance)
		require.Zero(t, pushes.count())

		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))
	})
}

func TestDeliverySaveUnknownAndTakeoverReconcilesWithHistoricalProof(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		o1 := testDeliveryOrder(scope, "tx-takeover-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
		o2 := testDeliveryOrder(scope, "tx-takeover-2", 17, 2, 3, 1999, map[int64]uint64{1: 28000})
		store := newMemoryDeliveryStore(scope, o1, o2)

		// Owner 1 commits Mongo CAS Save for o1, then loses the Save reply.
		node1 := new(loginNode)
		repo := newMemoryUserRepo(t, 17, nil)
		repo.loseReplyOnSave = true
		users := domain.NewUserDomain(repo)
		mgr1, stop1 := core.NewManagerWithSID(slog.Default(), node1, users, startup.ServerID(5))
		defer stop1()
		uc1 := ProvideUserUseCase(mgr1, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session1, err := mgr1.Connect(ctx, 17, new(pushRecorder))
		require.NoError(t, err)
		err = session1.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc1.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		// PG must still be unacked after Save reply loss.
		_, acked1 := store.isAcked("tx-takeover-1")
		require.False(t, acked1)

		// Owner 2 takes over, loads the historical DeliveryReceipt (boot-1/act-1/epoch-1),
		// acks o1 with that exact historical proof without double-granting, then delivers o2.
		repo.switchOwner(2, "boot-2", "act-2")
		node2 := new(loginNode)
		mgr2, stop2 := core.NewManagerWithSID(slog.Default(), node2, users, startup.ServerID(5))
		defer stop2()
		uc2 := ProvideUserUseCase(mgr2, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

		session2, err := mgr2.Connect(ctx, 17, new(pushRecorder))
		require.NoError(t, err)
		var sc2 *climsg.SCLogin
		require.NoError(t, session2.Call(func(c life.Context, _ *ownership.Window) error {
			sc2, err = uc2.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		// SCLogin already shows o1 (1000) persisted by owner 1, and does NOT show o2 yet.
		require.Equal(t, uint64(1000), sc2.User.Storage.Items[1])

		proof1, acked1 := store.isAcked("tx-takeover-1")
		require.True(t, acked1)
		require.Equal(t, int64(1), proof1.Epoch)
		require.Equal(t, "boot-1", proof1.BootID)
		require.Equal(t, "act-1", proof1.ActivationID)
		require.Equal(t, int64(2), proof1.Version)

		// Next tick confirms o2 with owner 2's proof.
		time.Sleep(time.Second)
		synctest.Wait()

		proof2, acked2 := store.isAcked("tx-takeover-2")
		require.True(t, acked2)
		require.Equal(t, int64(2), proof2.Epoch)
		require.Equal(t, "boot-2", proof2.BootID)
		require.Equal(t, "act-2", proof2.ActivationID)

		var finalBalance uint64
		require.NoError(t, session2.Call(func(c life.Context, _ *ownership.Window) error {
			finalBalance = c.(core.Context).User().Storage().Items[1].Amount()
			return nil
		}))
		require.Equal(t, uint64(29000), finalBalance)

		session2.Close()
		require.NoError(t, mgr2.Stop(t.Context()))
	})
}

func TestDeliveryAckUnknownConflictAndFencedOwner(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
	require.NoError(t, err)
	o1 := testDeliveryOrder(scope, "tx-ack-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
	o2 := testDeliveryOrder(scope, "tx-ack-2", 17, 2, 2, 999, map[int64]uint64{1: 12000})
	proof1 := settlement.DeliveryProof{Order: o1, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1"}

	t.Run("ack reply lost after commit rereads PG and advances", func(t *testing.T) {
		t.Parallel()
		store := newMemoryDeliveryStore(scope, o1, o2)
		store.ackThenFail = true
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = &proof1
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverPayment(c, false))
		require.NotNil(t, c.user.DeliveryPending)
		require.Equal(t, o2, *c.user.DeliveryPending)
		require.Equal(t, uint64(12000), c.user.Storage().Items[1].Amount())
		require.Equal(t, 1, c.immediate)
		gets, acks, nexts := store.callCounts()
		require.Equal(t, 2, gets) // initial Get + recheck Get after Ack error
		require.Equal(t, 1, acks)
		require.Equal(t, 1, nexts)
	})

	t.Run("ack error without commit blocks next order until confirmed", func(t *testing.T) {
		t.Parallel()
		store := newMemoryDeliveryStore(scope, o1, o2)
		store.ackErr = errors.New("pg timeout")
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = &proof1
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverPayment(c, false))
		require.Nil(t, c.user.DeliveryPending)
		require.Nil(t, c.user.Storage().Items[1])
		require.Zero(t, c.immediate)
		_, _, nexts := store.callCounts()
		require.Zero(t, nexts)

		// Next turn succeeds and advances to o2.
		require.NoError(t, uc.deliverPayment(c, false))
		require.NotNil(t, c.user.DeliveryPending)
		require.Equal(t, o2, *c.user.DeliveryPending)
		require.Equal(t, 1, c.immediate)
	})

	t.Run("proof conflict blocks advancing without overwriting receipt", func(t *testing.T) {
		t.Parallel()
		store := newMemoryDeliveryStore(scope, o1, o2)
		other := proof1
		other.Version = 99
		store.conflictProof = &other
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = &proof1
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverPayment(c, false))
		require.Nil(t, c.user.DeliveryPending)
		require.Equal(t, &proof1, c.user.DeliveryReceipt)
		require.Zero(t, c.immediate)
		_, acks, nexts := store.callCounts()
		require.Zero(t, acks)
		require.Zero(t, nexts)
	})

	t.Run("fenced owner makes zero PG calls", func(t *testing.T) {
		t.Parallel()
		store := newMemoryDeliveryStore(scope, o1)
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryValid = func() bool { return false }

		require.ErrorIs(t, uc.deliverPayment(c, false), ownership.ErrFenced)
		gets, acks, nexts := store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, acks)
		require.Zero(t, nexts)
	})

	t.Run("wrong uid order rejected for actual user", func(t *testing.T) {
		t.Parallel()
		otherUserOrder := testDeliveryOrder(scope, "tx-other-uid", 99, 1, 1, 99, map[int64]uint64{1: 1000})
		store := newMemoryDeliveryStore(scope)
		store.replayOrder = &otherUserOrder
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 23)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverPayment(c, false))
		require.Nil(t, c.user.DeliveryPending)
		require.Nil(t, c.user.Storage().Items[1])
		require.Zero(t, c.immediate)
	})
}

func TestDeliveryComboPrecheckFullCapacityInvalidAndRecovery(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		// Invalid item combo must keep whole order pending with zero mutation.
		badOrder := testDeliveryOrder(scope, "tx-bad-item", 17, 1, 1, 99, map[int64]uint64{1: 1000, 99999: 1})
		badStore := newMemoryDeliveryStore(scope, badOrder)
		ucBad := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: badStore}
		cBad := newDeliveryTestContext(t.Context(), 17)
		cBad.user.DeliveryValid = func() bool { return true }
		require.NoError(t, ucBad.deliverPayment(cBad, false))
		require.Nil(t, cBad.user.DeliveryPending)
		require.Nil(t, cBad.user.Storage().Items[1])
		require.Zero(t, cBad.changed)

		// Combo {1: 1000, 3: 50} with Steak (item 3, Max 100) starting at 80:
		// must block whole order without partial grant of item 1, then succeed after spend.
		comboOrder := testDeliveryOrder(scope, "tx-combo-1", 17, 1, 1, 99, map[int64]uint64{1: 1000, 3: 50})
		store := newMemoryDeliveryStore(scope, comboOrder)

		node := new(loginNode)
		repo := newMemoryUserRepo(t, 17, func(u *userobj.User) {
			steak := gamedata.GetResourceItemData(3)
			require.NotNil(t, steak)
			require.NoError(t, u.Storage().AddItemAt(steak, 80, time.Now()))
		})
		users := domain.NewUserDomain(repo)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()
		storageDo := storagedo.NewStorageDomain(slog.Default())
		uc := ProvideUserUseCase(mgr, users, storageDo, slog.Default(), store)

		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session, err := mgr.Connect(ctx, 17, new(pushRecorder))
		require.NoError(t, err)
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		// Blocked: item 1 untouched, item 3 still 80, zero Save, not acked.
		require.Zero(t, repo.saveCount())
		_, acked := store.isAcked("tx-combo-1")
		require.False(t, acked)
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.Nil(t, u.Storage().Items[1])
			require.Equal(t, uint64(80), u.Storage().Items[3].Amount())
			// Free capacity by spending 40 steaks (80 -> 40, fits +50 -> 90 <= 100).
			require.NoError(t, u.Storage().SubItem(gamedata.GetResourceItemData(3), 40))
			c.Changed(storageobj.ModuleKey)
			return nil
		}))

		// Tick 1 delivers whole combo atomically + checkpoints; Tick 2 acks PG.
		time.Sleep(time.Second)
		synctest.Wait()
		_, acked = store.isAcked("tx-combo-1")
		require.False(t, acked)

		time.Sleep(time.Second)
		synctest.Wait()
		_, acked = store.isAcked("tx-combo-1")
		require.True(t, acked)

		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.Equal(t, uint64(1000), u.Storage().Items[1].Amount())
			require.Equal(t, uint64(90), u.Storage().Items[3].Amount())
			return nil
		}))

		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))
	})
}

func TestDeliveryOrdinarySavePreservesReceiptAndRefusesDuplicateKey(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		o1 := testDeliveryOrder(scope, "tx-dup-1", 29, 1, 1, 99, map[int64]uint64{1: 1000})
		store := newMemoryDeliveryStore(scope, o1)

		node := new(loginNode)
		repo := newMemoryUserRepo(t, 29, nil)
		users := domain.NewUserDomain(repo)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()
		uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "29", xcontext.CtxOID, "29", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session, err := mgr.Connect(ctx, 29, new(pushRecorder))
		require.NoError(t, err)
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		time.Sleep(time.Second)
		synctest.Wait()
		proof1, acked := store.isAcked("tx-dup-1")
		require.True(t, acked)

		// Ordinary business update + save must preserve DeliveryReceipt intact.
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.UpdateName(c.(core.Context), &climsg.CSUpdateName{Name: "Alice"})
			return err
		}))
		// Force a buggy store to replay the same order key; delivery must refuse double-grant.
		store.mu.Lock()
		store.replayOrder = &o1
		store.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()

		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.Equal(t, uint64(1000), u.Storage().Items[1].Amount())
			require.NotNil(t, u.DeliveryReceipt)
			require.Equal(t, *proof1, *u.DeliveryReceipt)
			return nil
		}))

		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))
	})
}

func TestDeliveryConfirmedIdleProbeAndDelayedOrder(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	synctest.Test(t, func(t *testing.T) {
		scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
		require.NoError(t, err)

		o1 := testDeliveryOrder(scope, "tx-idle-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
		o2 := testDeliveryOrder(scope, "tx-idle-2", 17, 2, 2, 999, map[int64]uint64{1: 12000})
		store := newProbeMemoryDeliveryStore(scope, o1)

		node := new(loginNode)
		repo := newMemoryUserRepo(t, 17, nil)
		users := domain.NewUserDomain(repo)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()
		uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

		ctx := xcontext.AppendToServerContext(t.Context(),
			xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
		session, err := mgr.Connect(ctx, 17, new(pushRecorder))
		require.NoError(t, err)

		// Login immediately pulls o1 and CAS-saves; next tick confirms + acks o1 and caches deep copy.
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		time.Sleep(time.Second)
		synctest.Wait()
		proof1, acked := store.isAcked("tx-idle-1")
		require.True(t, acked)
		require.Zero(t, store.probeCount())

		// Verify deep copy isolation of DeliveryConfirmed in this activation.
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.NotNil(t, u.DeliveryReceipt)
			require.NotNil(t, u.DeliveryConfirmed)
			require.Equal(t, *proof1, *u.DeliveryConfirmed)
			require.NotSame(t, u.DeliveryReceipt, u.DeliveryConfirmed)
			return nil
		}))

		// 5 consecutive idle ticks: exact 5 HasPending, 0 Get, 0 NextPending, 0 Ack, 0 Save.
		baseGets, baseAcks, baseNexts := store.callCounts()
		baseProbes := store.probeCount()
		baseSaves := repo.saveCount()
		for range 5 {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		gets, acks, nexts := store.callCounts()
		require.Equal(t, baseProbes+5, store.probeCount())
		require.Equal(t, baseGets, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts, nexts)
		require.Equal(t, baseSaves, repo.saveCount())

		// Ordinary gameplay save preserves DeliveryConfirmed; subsequent idle tick still probes only.
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			_, err := uc.UpdateName(c.(core.Context), &climsg.CSUpdateName{Name: "IdleUser"})
			if err != nil {
				return err
			}
			c.ChangedImmediately()
			return nil
		}))
		time.Sleep(time.Second)
		synctest.Wait()
		gets, acks, nexts = store.callCounts()
		require.Equal(t, baseProbes+6, store.probeCount())
		require.Equal(t, baseGets, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts, nexts)

		// Enqueue delayed order o2: next tick probes true, re-verifies Get, pulls NextPending, grants & CAS-saves (clearing DeliveryConfirmed).
		store.mu.Lock()
		store.rows = append(store.rows, &memoryDeliveryRow{order: o2})
		store.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		gets, acks, nexts = store.callCounts()
		require.Equal(t, baseProbes+7, store.probeCount())
		require.Equal(t, baseGets+1, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts+1, nexts)
		_, acked2 := store.isAcked("tx-idle-2")
		require.False(t, acked2)
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.Nil(t, u.DeliveryConfirmed)
			require.Equal(t, uint64(13000), u.Storage().Items[1].Amount())
			return nil
		}))

		// Next tick confirms + acks o2 directly (no probe on unconfirmed receipt), then 5 idle ticks again yield 5 probes and 0 Get/NextPending/Ack.
		time.Sleep(time.Second)
		synctest.Wait()
		_, acked2 = store.isAcked("tx-idle-2")
		require.True(t, acked2)
		require.Equal(t, baseProbes+7, store.probeCount())

		baseGets, baseAcks, baseNexts = store.callCounts()
		baseProbes = store.probeCount()
		for range 5 {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		gets, acks, nexts = store.callCounts()
		require.Equal(t, baseProbes+5, store.probeCount())
		require.Equal(t, baseGets, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts, nexts)

		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))

		// Reload / takeover clears DeliveryConfirmed: Login re-checks Get + NextPending directly, then idle ticks use HasPending.
		repo.switchOwner(2, "boot-2", "act-2")
		mgr2, stop2 := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop2()
		uc2 := ProvideUserUseCase(mgr2, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)
		session2, err := mgr2.Connect(ctx, 17, new(pushRecorder))
		require.NoError(t, err)

		baseGets, baseAcks, baseNexts = store.callCounts()
		baseProbes = store.probeCount()
		require.NoError(t, session2.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			require.Nil(t, u.DeliveryConfirmed)
			_, err := uc2.Login(c.(core.Context), &climsg.CSLogin{})
			return err
		}))
		gets, acks, nexts = store.callCounts()
		require.Equal(t, baseProbes, store.probeCount())
		require.Equal(t, baseGets+1, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts+1, nexts)

		for range 5 {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		gets, acks, nexts = store.callCounts()
		require.Equal(t, baseProbes+5, store.probeCount())
		require.Equal(t, baseGets+1, gets)
		require.Equal(t, baseAcks, acks)
		require.Equal(t, baseNexts+1, nexts)

		session2.Close()
		require.NoError(t, mgr2.Stop(t.Context()))
	})
}

func TestDeliveryProbeConflictPoisonFencingAndFallback(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
	require.NoError(t, err)
	o1 := testDeliveryOrder(scope, "tx-probe-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
	o2 := testDeliveryOrder(scope, "tx-probe-2", 17, 2, 2, 999, map[int64]uint64{1: 12000})
	proof1 := settlement.DeliveryProof{Order: o1, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1"}

	t.Run("new order triggers Get recheck and blocks on proof conflict", func(t *testing.T) {
		t.Parallel()
		store := newProbeMemoryDeliveryStore(scope, o1)
		require.NoError(t, store.Ack(t.Context(), proof1))
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		// Idle tick only probes.
		require.NoError(t, uc.deliverTick(c))
		require.Equal(t, 1, store.probeCount())
		gets, acks, nexts := store.callCounts()
		require.Zero(t, gets)
		require.Equal(t, 1, acks) // initial setup Ack
		require.Zero(t, nexts)

		// Inject conflicting proof + new pending order o2: same turn re-runs Get, detects conflict, clears cache, blocks NextPending.
		bad := proof1
		bad.ActivationID = "tampered-act"
		store.conflictProof = &bad
		store.rows = append(store.rows, &memoryDeliveryRow{order: o2})
		require.NoError(t, uc.deliverTick(c))
		require.Equal(t, 2, store.probeCount())
		gets, _, nexts = store.callCounts()
		require.Equal(t, 1, gets)
		require.Zero(t, nexts)
		require.Nil(t, c.user.DeliveryConfirmed)
		require.Nil(t, c.user.DeliveryPending)
		require.Zero(t, c.immediate)
	})

	t.Run("store without PendingProbe preserves original confirm and fetch", func(t *testing.T) {
		t.Parallel()
		store := newMemoryDeliveryStore(scope, o1)
		require.NoError(t, store.Ack(t.Context(), proof1))
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverTick(c))
		gets, _, nexts := store.callCounts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, nexts)
	})

	t.Run("probe error skips Get and NextPending and recovers next tick", func(t *testing.T) {
		t.Parallel()
		store := newProbeMemoryDeliveryStore(scope, o1, o2)
		require.NoError(t, store.Ack(t.Context(), proof1))
		store.probeErr = errors.New("pg transient")
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverTick(c))
		require.Equal(t, 1, store.probeCount())
		gets, _, nexts := store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, nexts)
		require.NotNil(t, c.user.DeliveryConfirmed)

		// Next tick recovers cleanly once probe succeeds.
		store.probeErr = nil
		require.NoError(t, uc.deliverTick(c))
		require.Equal(t, 2, store.probeCount())
		gets, _, nexts = store.callCounts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, nexts)
		require.NotNil(t, c.user.DeliveryPending)
		require.Equal(t, o2, *c.user.DeliveryPending)
	})

	t.Run("fenced owner stops before HasPending and before recheck Get", func(t *testing.T) {
		t.Parallel()
		store := newProbeMemoryDeliveryStore(scope, o1, o2)
		require.NoError(t, store.Ack(t.Context(), proof1))
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return false }

		require.ErrorIs(t, uc.deliverTick(c), ownership.ErrFenced)
		require.Zero(t, store.probeCount())
		gets, _, nexts := store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, nexts)

		// Owner loses ownership during HasPending before recheck Get runs.
		valid := true
		c.user.DeliveryValid = func() bool { return valid }
		store.onProbe = func() { valid = false }
		require.ErrorIs(t, uc.deliverTick(c), ownership.ErrFenced)
		require.Equal(t, 1, store.probeCount())
		gets, _, nexts = store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, nexts)

		// Owner loses ownership during recheck Get before NextPending runs.
		valid = true
		store.onProbe = nil
		store.onGet = func() { valid = false }
		require.ErrorIs(t, uc.deliverTick(c), ownership.ErrFenced)
		require.Equal(t, 2, store.probeCount())
		gets, _, nexts = store.callCounts()
		require.Equal(t, 1, gets)
		require.Zero(t, nexts)
	})

	t.Run("canceled ctx skips RPCs and mid-probe cancel stops before Get", func(t *testing.T) {
		t.Parallel()
		store := newProbeMemoryDeliveryStore(scope, o1, o2)
		require.NoError(t, store.Ack(t.Context(), proof1))
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		c := newDeliveryTestContext(canceledCtx, 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverTick(c))
		require.Zero(t, store.probeCount())
		gets, _, nexts := store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, nexts)
		require.Equal(t, &proof1, c.user.DeliveryConfirmed)

		// Fencing still takes precedence over a canceled ctx.
		c.user.DeliveryValid = func() bool { return false }
		require.ErrorIs(t, uc.deliverTick(c), ownership.ErrFenced)

		// Mid-probe ctx cancellation prevents recheck Get / NextPending.
		liveCtx, liveCancel := context.WithCancel(t.Context())
		c2 := newDeliveryTestContext(liveCtx, 17)
		c2.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c2.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c2.user.DeliveryValid = func() bool { return true }
		store.onProbe = liveCancel
		require.NoError(t, uc.deliverTick(c2))
		require.Equal(t, 1, store.probeCount())
		gets, _, nexts = store.callCounts()
		require.Zero(t, gets)
		require.Zero(t, nexts)
	})

	t.Run("poison order after confirmed idle stays blocked with zero mutation", func(t *testing.T) {
		t.Parallel()
		poison := testDeliveryOrder(scope, "tx-poison-2", 17, 2, 2, 999, map[int64]uint64{1: 1000, 99999: 1})
		store := newProbeMemoryDeliveryStore(scope, o1, poison)
		require.NoError(t, store.Ack(t.Context(), proof1))
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryConfirmed = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverTick(c))
		require.Equal(t, 1, store.probeCount())
		gets, _, nexts := store.callCounts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, nexts)
		require.Nil(t, c.user.DeliveryPending)
		require.Nil(t, c.user.Storage().Items[1])
		require.Zero(t, c.immediate)
	})

	t.Run("uncommitted unknown Ack does not cache confirmed receipt", func(t *testing.T) {
		t.Parallel()
		store := newProbeMemoryDeliveryStore(scope, o1, o2)
		store.ackErr = errors.New("pg ack unknown")
		uc := &UserUseCase{log: slog.Default(), storageDo: storagedo.NewStorageDomain(slog.Default()), delivery: store}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
		c.user.DeliveryValid = func() bool { return true }

		require.NoError(t, uc.deliverTick(c))
		require.Nil(t, c.user.DeliveryConfirmed)
		require.Zero(t, store.probeCount())
		_, _, nexts := store.callCounts()
		require.Zero(t, nexts)

		// Next tick directly confirms + acks o1 (no HasPending) and advances to o2 in same turn.
		require.NoError(t, uc.deliverTick(c))
		require.Zero(t, store.probeCount())
		require.Equal(t, &proof1, c.user.DeliveryConfirmed)
		require.NotNil(t, c.user.DeliveryPending)
		require.Equal(t, o2, *c.user.DeliveryPending)
	})
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestNewDeliveryStoreMultiSIDGuard(t *testing.T) {
	label := &conf.Label{Profile: "dev", Color: "blue"}
	data := &conf.Data{Mongo: &conf.Data_Mongo{Database: "pantheon"}}

	// Invalid PANTHEON_MULTI_SID fails closed even when delivery is disabled.
	t.Setenv(startup.EnvMultiSID, "0")
	t.Setenv(settlement.DeliveryEnv, "0")
	store, err := NewDeliveryStore(label, data, nil)
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	require.Nil(t, store)

	// Multi-SID mode (including SID=1 and SID=7) allows startup when delivery is off.
	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)
		t.Setenv(settlement.DeliveryEnv, "0")
		store, err = NewDeliveryStore(label, data, nil)
		require.NoError(t, err)
		require.Nil(t, store)

		// Enabling automatic delivery in multi-SID mode is explicitly rejected.
		t.Setenv(settlement.DeliveryEnv, "1")
		store, err = NewDeliveryStore(label, data, nil)
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
		require.Nil(t, store)
	}
}
