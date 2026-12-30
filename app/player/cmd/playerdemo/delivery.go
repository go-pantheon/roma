package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/xnet"
	plunder "github.com/go-pantheon/roma/app/player/internal/app/plunder/gate/domain"
	storagebiz "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	userbiz "github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/gen/app/player/handler"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	deliveryDemoBudget      = 60 * time.Second
	deliveryWaitBudget      = 10 * time.Second
	deliveryReceiptBSONKey  = "payment_delivery_receipt"
	deliveryDemoStoreName   = "apple"
	deliveryDemoDatabase    = "demo"
	deliveryProductGift     = int64(1)
	deliveryProductBigGift  = int64(2)
	deliveryPriceGift       = int64(99)
	deliveryPriceBigGift    = int64(999)
	deliveryGiftItemAmount  = uint64(1000)
	deliveryBigGiftAmount   = uint64(12000)
	deliverySteakItemID     = int64(3)
	deliveryPrimaryItemID   = int64(1)
	deliveryUpdatedNickname = "Nova17"
)

type deliveryKey struct {
	scope   string
	store   string
	transID string
}

func deliveryKeyOf(d settlement.Delivery) deliveryKey {
	return deliveryKey{scope: d.Scope, store: d.Store, transID: d.TransID}
}

type ackFaultMode int

const (
	ackFaultNone ackFaultMode = iota
	ackFaultUnknownCommitted
	ackFaultUnknownUncommitted
)

type deliveryRecord struct {
	order settlement.Delivery
	acked bool
	proof *settlement.DeliveryProof
}

type deliveryStoreCounts struct {
	probe int
	next  int
	get   int
	ack   int
}

// memoryDeliveryStore simulates only the external settlement delivery queue.
// All grant, precheck, persistence and reconciliation logic runs in production Player code.
type memoryDeliveryStore struct {
	scope string

	mu         sync.Mutex
	changed    chan struct{}
	nextSeq    int64
	records    []*deliveryRecord
	index      map[deliveryKey]*deliveryRecord
	probeCalls int
	nextCalls  int
	getCalls   int
	ackCalls   int
	probeErr   error
	ackFault   ackFaultMode
}

var _ settlement.PendingProbe = (*memoryDeliveryStore)(nil)

func newMemoryDeliveryStore(scope string) *memoryDeliveryStore {
	return &memoryDeliveryStore{
		scope:   scope,
		changed: make(chan struct{}),
		index:   make(map[deliveryKey]*deliveryRecord),
	}
}

func (s *memoryDeliveryStore) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *memoryDeliveryStore) Scope() string {
	return s.scope
}

func (s *memoryDeliveryStore) enqueue(transID string, uid, product, cents int64, prize map[int64]uint64) settlement.Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	order := settlement.Delivery{
		Scope:   s.scope,
		Store:   deliveryDemoStoreName,
		TransID: transID,
		UID:     uid,
		Seq:     s.nextSeq,
		Product: product,
		Cents:   cents,
		Prize:   maps.Clone(prize),
	}
	rec := &deliveryRecord{order: cloneDeliveryOrder(order)}
	s.records = append(s.records, rec)
	s.index[deliveryKeyOf(order)] = rec
	s.notifyLocked()
	return cloneDeliveryOrder(order)
}

func (s *memoryDeliveryStore) setNextAckFault(mode ackFaultMode) {
	s.mu.Lock()
	s.ackFault = mode
	s.mu.Unlock()
}

func (s *memoryDeliveryStore) setNextProbeErr(err error) {
	s.mu.Lock()
	s.probeErr = err
	s.mu.Unlock()
}

func (s *memoryDeliveryStore) seedConflictingProof(order settlement.Delivery, proof settlement.DeliveryProof) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.index[deliveryKeyOf(order)]; ok {
		rec.acked = true
		rec.proof = cloneDeliveryProof(&proof)
		s.notifyLocked()
	}
}

func (s *memoryDeliveryStore) HasPending(ctx context.Context, uid int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if uid <= 0 {
		return false, settlement.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probeCalls++
	defer s.notifyLocked()
	if s.probeErr != nil {
		err := s.probeErr
		s.probeErr = nil
		return false, err
	}
	for _, rec := range s.records {
		if !rec.acked && rec.order.Scope == s.scope && rec.order.UID == uid {
			return true, nil
		}
	}
	return false, nil
}

func (s *memoryDeliveryStore) NextPending(ctx context.Context, uid int64) (*settlement.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if uid <= 0 {
		return nil, settlement.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCalls++
	defer s.notifyLocked()
	for _, rec := range s.records {
		if !rec.acked && rec.order.Scope == s.scope && rec.order.UID == uid {
			cp := cloneDeliveryOrder(rec.order)
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *memoryDeliveryStore) Get(ctx context.Context, order settlement.Delivery) (*settlement.DeliveryProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !order.Valid() {
		return nil, settlement.ErrInvalid
	}
	if order.Scope != s.scope {
		return nil, settlement.ErrConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getCalls++
	defer s.notifyLocked()
	rec, ok := s.index[deliveryKeyOf(order)]
	if !ok {
		return nil, settlement.ErrNotFound
	}
	if !reflect.DeepEqual(rec.order, order) {
		return nil, settlement.ErrConflict
	}
	if !rec.acked {
		return nil, nil
	}
	return cloneDeliveryProof(rec.proof), nil
}

func (s *memoryDeliveryStore) Ack(ctx context.Context, proof settlement.DeliveryProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !proof.Valid() {
		return settlement.ErrInvalid
	}
	if proof.Order.Scope != s.scope {
		return settlement.ErrConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ackCalls++
	defer s.notifyLocked()
	fault := s.ackFault
	s.ackFault = ackFaultNone

	rec, ok := s.index[deliveryKeyOf(proof.Order)]
	if !ok {
		return settlement.ErrNotFound
	}
	if !reflect.DeepEqual(rec.order, proof.Order) {
		return settlement.ErrConflict
	}
	if fault == ackFaultUnknownUncommitted {
		return ownership.ErrUnknown
	}
	if rec.acked {
		if reflect.DeepEqual(*rec.proof, proof) {
			if fault == ackFaultUnknownCommitted {
				return ownership.ErrUnknown
			}
			return nil
		}
		return settlement.ErrConflict
	}
	rec.acked = true
	rec.proof = cloneDeliveryProof(&proof)
	if fault == ackFaultUnknownCommitted {
		return ownership.ErrUnknown
	}
	return nil
}

func (s *memoryDeliveryStore) isAcked(order settlement.Delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.index[deliveryKeyOf(order)]
	return ok && rec.acked
}

func (s *memoryDeliveryStore) isPending(order settlement.Delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.index[deliveryKeyOf(order)]
	return ok && !rec.acked
}

func (s *memoryDeliveryStore) ackedProof(order settlement.Delivery) *settlement.DeliveryProof {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.index[deliveryKeyOf(order)]
	if !ok || !rec.acked {
		return nil
	}
	return cloneDeliveryProof(rec.proof)
}

func (s *memoryDeliveryStore) counts() deliveryStoreCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return deliveryStoreCounts{
		probe: s.probeCalls,
		next:  s.nextCalls,
		get:   s.getCalls,
		ack:   s.ackCalls,
	}
}

func (s *memoryDeliveryStore) wait(ctx context.Context, pred func() bool) error {
	waitCtx, cancel := context.WithTimeout(ctx, deliveryWaitBudget)
	defer cancel()
	for {
		// Snapshot the notification channel before unlocking so pred can safely
		// acquire s.mu without deadlock and no concurrent notifyLocked is missed.
		s.mu.Lock()
		ch := s.changed
		s.mu.Unlock()
		if pred() {
			return nil
		}
		select {
		case <-ch:
		case <-waitCtx.Done():
			return waitCtx.Err()
		}
	}
}

func cloneDeliveryOrder(d settlement.Delivery) settlement.Delivery {
	d.Prize = maps.Clone(d.Prize)
	return d
}

func cloneDeliveryProof(p *settlement.DeliveryProof) *settlement.DeliveryProof {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Order = cloneDeliveryOrder(p.Order)
	return &cp
}

type saveFaultMode int

const (
	saveFaultNone saveFaultMode = iota
	saveFaultUnknownCommitted
	saveFaultUnknownUncommitted
)

type deliverySaveStats struct {
	totalSaves       int
	deliverySaves    int
	nonDeliverySaves int
	receiptChanges   int
	acquiredAt       time.Time
	observedAt       time.Time
}

// deliveryUserRepo wraps memoryUserRepo to inject external storage Save-unknown faults
// and lease-expiry owner handovers while preserving real BSON CAS semantics.
type deliveryUserRepo struct {
	*memoryUserRepo

	faultMu          sync.Mutex
	saveFault        saveFaultMode
	onSave           func()
	totalSaves       int
	deliverySaves    int
	nonDeliverySaves int
	receiptChanges   int
	lastReceipt      bson.M
	acquiredAt       time.Time
}

func newDeliveryUserRepo(node *localNode) *deliveryUserRepo {
	return &deliveryUserRepo{
		memoryUserRepo: newMemoryUserRepo(node, false),
	}
}

func (r *deliveryUserRepo) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	tok, raw, err := r.memoryUserRepo.Acquire(ctx, id, create)
	if err != nil {
		return ownership.Token{}, nil, err
	}
	var receipt bson.M
	if doc, docErr := r.Doc(); docErr == nil {
		_, receipt, _ = deliveryReceiptSnapshot(doc)
	}
	r.faultMu.Lock()
	r.acquiredAt = time.Now()
	r.nonDeliverySaves = 0
	r.lastReceipt = receipt
	r.faultMu.Unlock()
	return tok, raw, nil
}

func (r *deliveryUserRepo) setNextSaveFault(mode saveFaultMode) {
	r.faultMu.Lock()
	r.saveFault = mode
	r.faultMu.Unlock()
}

func (r *deliveryUserRepo) setOnSave(fn func()) {
	r.faultMu.Lock()
	r.onSave = fn
	r.faultMu.Unlock()
}

func (r *deliveryUserRepo) Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	r.faultMu.Lock()
	fault := r.saveFault
	r.saveFault = saveFaultNone
	hook := r.onSave
	r.faultMu.Unlock()

	if hook != nil {
		hook()
	}
	switch fault {
	case saveFaultUnknownUncommitted:
		return ownership.ErrUnknown
	case saveFaultUnknownCommitted:
		if err := r.memoryUserRepo.Save(ctx, id, t, version, set); err != nil {
			return err
		}
		r.recordCommittedSave(version, set)
		return ownership.ErrUnknown
	default:
		if err := r.memoryUserRepo.Save(ctx, id, t, version, set); err != nil {
			return err
		}
		r.recordCommittedSave(version, set)
		return nil
	}
}

func (r *deliveryUserRepo) recordCommittedSave(version int64, set bson.M) {
	receiptVer, receipt, hasReceipt := deliveryReceiptSnapshot(set)
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	r.totalSaves++
	if !reflect.DeepEqual(receipt, r.lastReceipt) {
		r.receiptChanges++
	}
	r.lastReceipt = receipt
	if hasReceipt && receiptVer == version+1 {
		r.deliverySaves++
	} else if version > 0 {
		r.nonDeliverySaves++
	}
}

func (r *deliveryUserRepo) saveStats() deliverySaveStats {
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	return deliverySaveStats{
		totalSaves:       r.totalSaves,
		deliverySaves:    r.deliverySaves,
		nonDeliverySaves: r.nonDeliverySaves,
		receiptChanges:   r.receiptChanges,
		acquiredAt:       r.acquiredAt,
		observedAt:       time.Now(),
	}
}

func deliveryReceiptSnapshot(doc bson.M) (int64, bson.M, bool) {
	v, exists := doc[deliveryReceiptBSONKey]
	if !exists || v == nil {
		return 0, nil, false
	}
	copied, err := cloneBSONDoc(bson.M{deliveryReceiptBSONKey: v})
	if err != nil {
		return 0, nil, false
	}
	m, ok := copied[deliveryReceiptBSONKey].(bson.M)
	if !ok {
		return 0, nil, false
	}
	ver, _ := bsonInt64(m["version"])
	return ver, m, true
}

func verifyIdleWindowSaves(before, after deliverySaveStats, label string) error {
	if !before.acquiredAt.Equal(after.acquiredAt) {
		return fmt.Errorf("%s保存窗口跨激活比较: before=%+v after=%+v", label, before, after)
	}
	if after.deliverySaves != before.deliverySaves {
		return fmt.Errorf("%s触发了立即发货落盘: deliverySaves=%d/%d", label, before.deliverySaves, after.deliverySaves)
	}
	if after.receiptChanges != before.receiptChanges {
		return fmt.Errorf("%s修改了持久化兑现证明: receiptChanges=%d/%d", label, before.receiptChanges, after.receiptChanges)
	}
	deltaNonDelivery := after.nonDeliverySaves - before.nonDeliverySaves
	if deltaNonDelivery < 0 {
		return fmt.Errorf("%s保存计数异常回退: before=%+v after=%+v", label, before, after)
	}
	maxActivationPeriodic := 0
	if !after.acquiredAt.IsZero() && after.observedAt.After(after.acquiredAt) {
		maxActivationPeriodic = int(after.observedAt.Sub(after.acquiredAt) / constants.WorkerPersistTickDuration)
	}
	windowElapsed := max(after.observedAt.Sub(before.observedAt), 0)
	maxWindowPeriodic := int(windowElapsed/constants.WorkerPersistTickDuration) + 1
	if after.nonDeliverySaves > maxActivationPeriodic || deltaNonDelivery > maxWindowPeriodic {
		return fmt.Errorf(
			"%s出现超出正常周期落盘频率的额外保存: nonDelivery=%d/%d maxActivation=%d maxWindow=%d",
			label, before.nonDeliverySaves, after.nonDeliverySaves, maxActivationPeriodic, maxWindowPeriodic,
		)
	}
	return nil
}

func verifyMemoryDeliveryState(
	balance uint64,
	receipt *settlement.DeliveryProof,
	pending *settlement.Delivery,
	wantItem uint64,
	wantProof *settlement.DeliveryProof,
	label string,
) error {
	if balance != wantItem {
		return fmt.Errorf("%s内存库存余额异常: got=%d want=%d", label, balance, wantItem)
	}
	if pending != nil {
		return fmt.Errorf("%s出现未预期待落盘兑现标记: %+v", label, pending)
	}
	if !reflect.DeepEqual(receipt, wantProof) {
		return fmt.Errorf("%s内存兑现证明异常: got=%+v want=%+v", label, receipt, wantProof)
	}
	return nil
}

func verifyPersistedDeliveryState(repo *deliveryUserRepo, wantItem uint64, wantProof *settlement.DeliveryProof, label string) error {
	saved, err := savedUser(repo.memoryUserRepo)
	if err != nil {
		return err
	}
	if got := saved.Modules["storage"].GetStorage().GetItems()[deliveryPrimaryItemID]; got != wantItem {
		return fmt.Errorf("%s持久化库存余额异常: got=%d want=%d", label, got, wantItem)
	}
	doc, err := repo.Doc()
	if err != nil {
		return err
	}
	ver, receiptDoc, ok := deliveryReceiptSnapshot(doc)
	if wantProof == nil {
		if ok {
			return fmt.Errorf("%s持久化文档不应包含兑现证明", label)
		}
		return nil
	}
	if !ok || ver != wantProof.Version ||
		receiptDoc["trans_id"] != wantProof.Order.TransID ||
		receiptDoc["activation_id"] != wantProof.ActivationID {
		return fmt.Errorf("%s持久化兑现证明异常: doc=%+v want=%+v", label, receiptDoc, wantProof)
	}
	if ep, epOK := bsonInt64(receiptDoc["epoch"]); !epOK || ep != wantProof.Epoch {
		return fmt.Errorf("%s持久化兑现证明代次异常: doc=%+v want=%+v", label, receiptDoc, wantProof)
	}
	return nil
}

// handover simulates lease expiry after the old node retires so a fresh owner
// can acquire Epoch+1 against the exact same persisted BSON snapshot.
func (r *deliveryUserRepo) handover(oldNode, newNode *localNode) {
	if oldNode != nil {
		oldNode.Retire()
	}
	r.mu.Lock()
	r.node = newNode
	r.held = false
	r.token = ownership.Token{Epoch: r.epoch}
	r.mu.Unlock()
}

func (r *deliveryUserRepo) mutateDoc(fn func(bson.M)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.exists {
		return ownership.ErrMissing
	}
	fn(r.doc)
	return nil
}

type deliveryPushTrace struct {
	mu          sync.Mutex
	itemPushes  int
	otherPushes int
}

func (t *deliveryPushTrace) receive(out xnet.TunnelMessage) error {
	resp, ok := out.(*intra.TunnelResponse)
	if !ok {
		return nil
	}
	defer handler.PutPlayerTunnelResponse(resp)
	t.mu.Lock()
	if resp.Mod == int32(mod.ModuleID_Storage) && resp.Seq == int32(seq.StorageSeq_PushItemUpdated) {
		t.itemPushes++
	} else {
		t.otherPushes++
	}
	t.mu.Unlock()
	return nil
}

func (t *deliveryPushTrace) itemPushCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.itemPushes
}

type deliveryRuntime struct {
	repo    *deliveryUserRepo
	mgr     *core.Manager
	storage *storagedo.StorageDomain
	users   *userbiz.UserUseCase
}

func newDeliveryRuntime(repo *deliveryUserRepo, store settlement.DeliveryStore, beforeUserTick func(core.Context) error) *deliveryRuntime {
	log := slog.Default()
	userDo := domain.NewUserDomain(repo)
	mgr, _ := core.NewManager(log, repo.node, userDo)
	inventory := storagedo.NewStorageDomain(log)
	storagebiz.NewStorageUseCase(mgr, log, inventory, plunder.NewPlunderDomain(log))
	if beforeUserTick != nil {
		mgr.RegisterSecondTick(beforeUserTick)
	}
	uc := userbiz.NewUserUseCase(mgr, userDo, inventory, log)
	if store != nil {
		uc.SetDeliveryStore(store)
	}
	return &deliveryRuntime{
		repo:    repo,
		mgr:     mgr,
		storage: inventory,
		users:   uc,
	}
}

func runDeliveryDemo(ctx context.Context, out io.Writer) error {
	demoCtx, cancel := context.WithTimeout(ctx, deliveryDemoBudget)
	defer cancel()

	scope, err := settlement.DeliveryScope(profile.ProfileDev, demoColor, deliveryDemoDatabase)
	if err != nil {
		return err
	}
	if err := deliveryLoginAndOnline(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliveryIdleProbeArrivalAndConflict(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliveryFullInventoryRetention(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliveryLegacyAndCorrupt(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliverySaveUnknown(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliveryAckUnknownAndTakeover(demoCtx, scope, out); err != nil {
		return err
	}
	if err := deliveryReadOnlyDiagnosis(scope, out); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "DELIVERY_OK")
	return err
}

func callLogin(s *life.Session, uc *userbiz.UserUseCase) (*msg.SCLogin, error) {
	var reply *msg.SCLogin
	err := s.Call(func(c life.Context, _ *ownership.Window) error {
		var loginErr error
		reply, loginErr = uc.Login(c.(core.Context), &msg.CSLogin{})
		return loginErr
	})
	return reply, err
}

func deliveryLoginAndOnline(ctx context.Context, scope string, out io.Writer) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)
	store := newMemoryDeliveryStore(scope)
	otherOrder := store.enqueue("tx-other-uid", demoUID+1, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: deliveryGiftItemAmount})
	order1 := store.enqueue("tx-login-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: deliveryGiftItemAmount})

	var (
		regularTickMu      sync.Mutex
		savesBeforeOrder2  int
		order2Queued       bool
		sawOrder2InRegTick bool
	)
	rt := newDeliveryRuntime(repo, store, func(c core.Context) error {
		var bal uint64
		if item := c.User().Storage().Items[deliveryPrimaryItemID]; item != nil {
			bal = item.Amount()
		}
		regularTickMu.Lock()
		// Regular second-tick callbacks must never observe unsaved Order 2 balance before checkpoint.
		if order2Queued && bal == deliveryGiftItemAmount+deliveryBigGiftAmount && repo.saveStats().deliverySaves <= savesBeforeOrder2 {
			sawOrder2InRegTick = true
		}
		regularTickMu.Unlock()
		return nil
	})
	pushes := new(deliveryPushTrace)
	var ackCountAtSave atomic.Int64
	repo.setOnSave(func() {
		ackCountAtSave.Store(int64(store.counts().ack))
	})

	s, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-login"), demoUID, core.NewResponser(pushes.receive))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	proof2, err := verifyLoginAndOnlineSession(ctx, rt, s, store, pushes, order1, otherOrder, &ackCountAtSave, &regularTickMu, &savesBeforeOrder2, &order2Queued, &sawOrder2InRegTick)
	s.Close()
	if err = finishPlayer(ctx, rt.mgr, err); err != nil {
		return err
	}
	firstSnap := repo.Snapshot()
	if err := checkRelease(node, repoSnapshot{}, firstSnap); err != nil {
		return err
	}

	// Reload in a fresh manager: verify balances, preserved receipt, and zero duplicate grants.
	reloadRT := newDeliveryRuntime(repo, store, nil)
	reloadErr := verifyDeliveryReload(ctx, reloadRT, store, proof2)
	if err := finishPlayer(ctx, reloadRT.mgr, reloadErr); err != nil {
		return err
	}
	if err := checkDeliveryRelease(node, firstSnap, repo.Snapshot()); err != nil {
		return err
	}
	saved, err := savedUser(repo.memoryUserRepo)
	if err != nil {
		return err
	}
	wantTotal := deliveryGiftItemAmount + deliveryBigGiftAmount
	if saved.Modules["storage"].GetStorage().GetItems()[deliveryPrimaryItemID] != wantTotal {
		return errors.New("重载落盘后的库存余额异常")
	}
	_, err = fmt.Fprintln(out, "登录延迟可见、在线周期顺位兑现与重载幂等核对通过。")
	return err
}

func checkDeliveryRelease(node ownership.Node, prev, snap repoSnapshot) error {
	n := prev.acquires + 1
	t := snap.lastToken
	if !node.Valid() || !snap.exists || snap.held || snap.acquires != n || snap.releases != n ||
		t != snap.releaseToken || t.Epoch != int64(n) || t.BootID != node.BootID() ||
		t.ActivationID == "" || t.ActivationID == prev.lastToken.ActivationID {
		return fmt.Errorf("第 %d 次激活的写权获取或释放记录异常", n)
	}
	if snap.saves < prev.saves || snap.version != int64(snap.saves) {
		return fmt.Errorf("第 %d 次激活后版本或保存次数异常：%d，%d", n, snap.version, snap.saves)
	}
	return nil
}

func verifyLoginAndOnlineSession(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
	pushes *deliveryPushTrace,
	order1 settlement.Delivery,
	otherOrder settlement.Delivery,
	ackCountAtSave *atomic.Int64,
	regularTickMu *sync.Mutex,
	savesBeforeOrder2 *int,
	order2Queued *bool,
	sawOrder2InRegTick *bool,
) (*settlement.DeliveryProof, error) {
	proof1, err := verifyLoginDeliveryStep(ctx, rt, s, store, pushes, order1, otherOrder, ackCountAtSave)
	if err != nil {
		return nil, err
	}
	return verifyOnlineDeliveryStep(ctx, rt, s, store, pushes, proof1, otherOrder, regularTickMu, savesBeforeOrder2, order2Queued, sawOrder2InRegTick)
}

func verifyLoginDeliveryStep(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
	pushes *deliveryPushTrace,
	order1 settlement.Delivery,
	otherOrder settlement.Delivery,
	ackCountAtSave *atomic.Int64,
) (*settlement.DeliveryProof, error) {
	beforeSaves := rt.repo.Snapshot().saves
	var (
		loginReply       *msg.SCLogin
		savesInsideLogin int
		acksInsideLogin  int
		tok              = s.Token()
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		var loginErr error
		loginReply, loginErr = rt.users.Login(c.(core.Context), &msg.CSLogin{})
		savesInsideLogin = rt.repo.Snapshot().saves
		acksInsideLogin = store.counts().ack
		return loginErr
	}); err != nil {
		return nil, err
	}
	rt.repo.setOnSave(nil)
	if loginReply.GetCode() != msg.SCLogin_Succeeded || loginReply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID] != 0 {
		return nil, errors.New("登录回包泄露了未保存的新订单余额")
	}
	if savesInsideLogin != beforeSaves || acksInsideLogin != 0 || ackCountAtSave.Load() != 0 || pushes.itemPushCount() != 0 {
		return nil, errors.New("登录同轮出现了同步保存、同轮推送或同轮 ack")
	}
	saveAfterOrder1 := rt.repo.Snapshot()
	if saveAfterOrder1.saves <= beforeSaves {
		return nil, errors.New("登录兑现后未由 Worker 异步落盘")
	}
	if err := store.wait(ctx, func() bool { return store.isAcked(order1) }); err != nil {
		return nil, fmt.Errorf("等待登录单周期 ack 超时: %w", err)
	}
	if store.isAcked(otherOrder) {
		return nil, errors.New("其他用户的待发订单被错误兑现")
	}
	proof1 := store.ackedProof(order1)
	if proof1 == nil || proof1.Version != saveAfterOrder1.version ||
		proof1.Epoch != tok.Epoch || proof1.BootID != tok.BootID || proof1.ActivationID != tok.ActivationID {
		return nil, errors.New("登录单持久化证明与快照版本或写权令牌不符")
	}
	replyAfterOrder1, err := callLogin(s, rt.users)
	if err != nil {
		return nil, err
	}
	if replyAfterOrder1.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID] != deliveryGiftItemAmount {
		return nil, errors.New("登录单持久化后正式登录未见到余额")
	}
	return proof1, nil
}

func verifyOnlineDeliveryStep(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
	pushes *deliveryPushTrace,
	proof1 *settlement.DeliveryProof,
	otherOrder settlement.Delivery,
	regularTickMu *sync.Mutex,
	savesBeforeOrder2 *int,
	order2Queued *bool,
	sawOrder2InRegTick *bool,
) (*settlement.DeliveryProof, error) {
	tok := s.Token()
	rt.repo.setOnSave(nil)
	regularTickMu.Lock()
	*savesBeforeOrder2 = rt.repo.saveStats().deliverySaves
	*order2Queued = true
	regularTickMu.Unlock()
	order2 := store.enqueue("tx-online-2", demoUID, deliveryProductBigGift, deliveryPriceBigGift, map[int64]uint64{deliveryPrimaryItemID: deliveryBigGiftAmount})
	if err := store.wait(ctx, func() bool { return store.isAcked(order2) }); err != nil {
		return nil, fmt.Errorf("等待在线周期单兑现与 ack 超时: %w", err)
	}
	if store.isAcked(otherOrder) {
		return nil, errors.New("在线周期错误兑现了其他用户的订单")
	}
	regularTickMu.Lock()
	leaked := *sawOrder2InRegTick
	regularTickMu.Unlock()
	if leaked || pushes.itemPushCount() != 0 {
		return nil, errors.New("在线周期兑现未排在常规库存回调之后或触发了同轮推送")
	}
	proof2 := store.ackedProof(order2)
	if proof2 == nil || proof2.Version <= proof1.Version || proof2.Epoch != tok.Epoch {
		return nil, errors.New("在线周期单持久化证明异常")
	}

	// Ordinary gameplay write must succeed and preserve the historical delivery proof unchanged.
	var receiptAfterName *settlement.DeliveryProof
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		reply, err := rt.users.UpdateName(c.(core.Context), &msg.CSUpdateName{Name: deliveryUpdatedNickname})
		if err != nil {
			return err
		}
		if reply.GetCode() != msg.SCUpdateName_Succeeded {
			return fmt.Errorf("普通改名业务受影响: %s", reply.GetCode())
		}
		c.ChangedImmediately()
		return nil
	}); err != nil {
		return nil, err
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		receiptAfterName = cloneDeliveryProof(c.(core.Context).User().DeliveryReceipt)
		return nil
	}); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(receiptAfterName, proof2) {
		return nil, errors.New("普通业务保存改写了历史兑现证明")
	}
	replyAfterOnline, err := callLogin(s, rt.users)
	if err != nil {
		return nil, err
	}
	wantTotal := deliveryGiftItemAmount + deliveryBigGiftAmount
	if replyAfterOnline.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID] != wantTotal ||
		replyAfterOnline.GetUser().GetBasic().GetName() != deliveryUpdatedNickname {
		return nil, errors.New("在线周期单兑现后正式查询余额或昵称不符")
	}
	return proof2, nil
}

func verifyDeliveryReload(ctx context.Context, rt *deliveryRuntime, store *memoryDeliveryStore, wantProof *settlement.DeliveryProof) error {
	s, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-reload"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return err
	}
	defer s.Close()
	beforeReloadSaves := rt.repo.saveStats()
	beforeLogin := store.counts()
	reply, err := callLogin(s, rt.users)
	if err != nil {
		return err
	}
	wantTotal := deliveryGiftItemAmount + deliveryBigGiftAmount
	if reply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID] != wantTotal ||
		reply.GetUser().GetBasic().GetName() != deliveryUpdatedNickname {
		return errors.New("重载后余额或昵称不符")
	}
	var afterLogin deliveryStoreCounts
	if err := s.Call(func(life.Context, *ownership.Window) error {
		afterLogin = store.counts()
		return nil
	}); err != nil {
		return err
	}
	if afterLogin.get < beforeLogin.get+1 || afterLogin.next < beforeLogin.next+1 || afterLogin.ack != beforeLogin.ack {
		return fmt.Errorf("重载登录未执行正式回执确认与首轮查单: before=%+v after=%+v", beforeLogin, afterLogin)
	}
	if err := store.wait(ctx, func() bool {
		return store.counts().probe >= afterLogin.probe+2
	}); err != nil {
		return err
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		afterIdle := store.counts()
		if afterIdle.probe < afterLogin.probe+2 || afterIdle.get != afterLogin.get ||
			afterIdle.next != afterLogin.next || afterIdle.ack != afterLogin.ack {
			return fmt.Errorf("重载后空闲周期仍触发重复重查询: start=%+v end=%+v", afterLogin, afterIdle)
		}
		if err := verifyIdleWindowSaves(beforeReloadSaves, rt.repo.saveStats(), "无新单重载空闲周期"); err != nil {
			return err
		}
		u := c.(core.Context).User()
		got := u.Storage().EncodeClient().Items[deliveryPrimaryItemID]
		return verifyMemoryDeliveryState(got, u.DeliveryReceipt, u.DeliveryPending, wantTotal, wantProof, "无新单重载空闲周期")
	}); err != nil {
		return err
	}
	return verifyPersistedDeliveryState(rt.repo, wantTotal, wantProof, "无新单重载空闲周期")
}

type idleProbeArrivalState struct {
	order2 settlement.Delivery
	proof2 *settlement.DeliveryProof
	counts deliveryStoreCounts
	saves  deliverySaveStats
}

func deliveryIdleProbeArrivalAndConflict(ctx context.Context, scope string, out io.Writer) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)
	store := newMemoryDeliveryStore(scope)
	rt := newDeliveryRuntime(repo, store, nil)

	s, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-idle-probe"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	runErr := func() error {
		arrival, err := verifyIdleProbeAndArrival(ctx, rt, s, store)
		if err != nil {
			return err
		}
		return verifyIdleProbeConflictBlocksAdvance(ctx, rt, s, store, arrival)
	}()
	s.Close()
	if err := finishPlayer(ctx, rt.mgr, runErr); err != nil {
		return err
	}
	if err := checkRelease(node, repoSnapshot{}, repo.Snapshot()); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "空闲周期轻量探测、新单到账复核与冲突阻断核对通过。")
	return err
}

type idleProbeWindowState struct {
	proof1 *settlement.DeliveryProof
	counts deliveryStoreCounts
	saves  deliverySaveStats
}

func verifyIdleProbeAndArrival(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
) (idleProbeArrivalState, error) {
	idleState, err := verifyIdleProbeFiveTicks(ctx, rt, s, store)
	if err != nil {
		return idleProbeArrivalState{}, err
	}
	return verifyIdleProbeErrorAndArrival(ctx, rt, s, store, idleState)
}

func verifyIdleProbeFiveTicks(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
) (idleProbeWindowState, error) {
	order1 := store.enqueue("tx-probe-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 100})
	if _, err := callLogin(s, rt.users); err != nil {
		return idleProbeWindowState{}, err
	}
	if err := store.wait(ctx, func() bool { return store.isAcked(order1) }); err != nil {
		return idleProbeWindowState{}, fmt.Errorf("等待首单确认超时: %w", err)
	}

	// Synchronize on the single-key worker goroutine so the Ack tick's post-confirm
	// NextPending has finished before measuring 5 idle probe ticks.
	var (
		idleStart      deliveryStoreCounts
		idleStartSaves deliverySaveStats
		proof1         *settlement.DeliveryProof
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		idleStart = store.counts()
		idleStartSaves = rt.repo.saveStats()
		proof1 = cloneDeliveryProof(u.DeliveryReceipt)
		if proof1 == nil || proof1.Order.TransID != order1.TransID || u.DeliveryPending != nil {
			return fmt.Errorf("首单确认后状态异常: proof=%+v pending=%+v", proof1, u.DeliveryPending)
		}
		return nil
	}); err != nil {
		return idleProbeWindowState{}, err
	}

	if err := store.wait(ctx, func() bool {
		return store.counts().probe >= idleStart.probe+5
	}); err != nil {
		return idleProbeWindowState{}, fmt.Errorf("等待空闲周期 5 次轻探测超时: %w", err)
	}

	// Synchronize on the worker after the 5th idle probe tick finishes, then inject a
	// transient probe error and verify recovery without redundant re-queries or session drop.
	var (
		idleEnd      deliveryStoreCounts
		idleEndSaves deliverySaveStats
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		idleEnd = store.counts()
		idleEndSaves = rt.repo.saveStats()
		if err := verifyMemoryDeliveryState(
			u.Storage().EncodeClient().Items[deliveryPrimaryItemID],
			u.DeliveryReceipt,
			u.DeliveryPending,
			100,
			proof1,
			"空闲期 5 次轻探测",
		); err != nil {
			return err
		}
		store.setNextProbeErr(ownership.ErrUnknown)
		return nil
	}); err != nil {
		return idleProbeWindowState{}, err
	}
	if idleEnd.probe < idleStart.probe+5 || idleEnd.get != idleStart.get ||
		idleEnd.next != idleStart.next || idleEnd.ack != idleStart.ack {
		return idleProbeWindowState{}, fmt.Errorf("空闲期 5 次轻探测出现重复重查询: start=%+v end=%+v", idleStart, idleEnd)
	}
	if err := verifyIdleWindowSaves(idleStartSaves, idleEndSaves, "空闲期 5 次轻探测"); err != nil {
		return idleProbeWindowState{}, err
	}
	if err := verifyPersistedDeliveryState(rt.repo, 100, proof1, "空闲期 5 次轻探测"); err != nil {
		return idleProbeWindowState{}, err
	}
	return idleProbeWindowState{
		proof1: proof1,
		counts: idleEnd,
		saves:  idleEndSaves,
	}, nil
}

func verifyIdleProbeErrorAndArrival(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
	idle idleProbeWindowState,
) (idleProbeArrivalState, error) {
	if err := store.wait(ctx, func() bool {
		return store.counts().probe >= idle.counts.probe+1
	}); err != nil {
		return idleProbeArrivalState{}, fmt.Errorf("等待探针故障注入周期超时: %w", err)
	}

	// Enqueue next order while idle in the same activation: first verify the error-probe
	// tick triggered no redundant queries or delivery saves, then verify probe detects order2,
	// re-runs Get on the cached receipt in the same turn, and fetches/acks order2.
	var (
		afterErrProbe deliveryStoreCounts
		afterErrSaves deliverySaveStats
		order2        settlement.Delivery
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		afterErrProbe = store.counts()
		afterErrSaves = rt.repo.saveStats()
		if err := verifyMemoryDeliveryState(
			u.Storage().EncodeClient().Items[deliveryPrimaryItemID],
			u.DeliveryReceipt,
			u.DeliveryPending,
			100,
			idle.proof1,
			"探针故障周期",
		); err != nil {
			return err
		}
		order2 = store.enqueue("tx-probe-2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 250})
		return nil
	}); err != nil {
		return idleProbeArrivalState{}, err
	}
	if afterErrProbe.probe < idle.counts.probe+1 || afterErrProbe.get != idle.counts.get ||
		afterErrProbe.next != idle.counts.next || afterErrProbe.ack != idle.counts.ack {
		return idleProbeArrivalState{}, fmt.Errorf("探针故障周期错误触发了重查询: before=%+v after=%+v", idle.counts, afterErrProbe)
	}
	if err := verifyIdleWindowSaves(idle.saves, afterErrSaves, "探针故障周期"); err != nil {
		return idleProbeArrivalState{}, err
	}
	if err := store.wait(ctx, func() bool { return store.isAcked(order2) }); err != nil {
		return idleProbeArrivalState{}, fmt.Errorf("空闲期新单到账确认超时: %w", err)
	}

	var (
		afterArrival      deliveryStoreCounts
		afterArrivalSaves deliverySaveStats
		proof2            *settlement.DeliveryProof
		balance           uint64
		pending           *settlement.Delivery
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		afterArrival = store.counts()
		afterArrivalSaves = rt.repo.saveStats()
		proof2 = cloneDeliveryProof(u.DeliveryReceipt)
		balance = u.Storage().EncodeClient().Items[deliveryPrimaryItemID]
		if u.DeliveryPending != nil {
			cp := cloneDeliveryOrder(*u.DeliveryPending)
			pending = &cp
		}
		return nil
	}); err != nil {
		return idleProbeArrivalState{}, err
	}
	if afterArrival.probe < afterErrProbe.probe+1 || afterArrival.get < afterErrProbe.get+1 ||
		afterArrival.next < afterErrProbe.next+1 || afterArrival.ack != afterErrProbe.ack+1 {
		return idleProbeArrivalState{}, fmt.Errorf("空闲期新单到账未按探测→Get对账→拉单→确认执行: before=%+v after=%+v", afterErrProbe, afterArrival)
	}
	if afterArrivalSaves.deliverySaves != afterErrSaves.deliverySaves+1 ||
		afterArrivalSaves.receiptChanges != afterErrSaves.receiptChanges+1 {
		return idleProbeArrivalState{}, fmt.Errorf("空闲期新单到账发货落盘计数异常: before=%+v after=%+v", afterErrSaves, afterArrivalSaves)
	}
	if proof2 == nil || proof2.Order.TransID != order2.TransID || balance != 350 || pending != nil {
		return idleProbeArrivalState{}, fmt.Errorf("空闲期新单到账后余额或证明异常: balance=%d proof=%+v pending=%+v", balance, proof2, pending)
	}
	if err := verifyPersistedDeliveryState(rt.repo, 350, proof2, "空闲期新单到账"); err != nil {
		return idleProbeArrivalState{}, err
	}
	return idleProbeArrivalState{
		order2: order2,
		proof2: proof2,
		counts: afterArrival,
		saves:  afterArrivalSaves,
	}, nil
}

func verifyIdleProbeConflictBlocksAdvance(
	ctx context.Context,
	rt *deliveryRuntime,
	s *life.Session,
	store *memoryDeliveryStore,
	arrival idleProbeArrivalState,
) error {
	// Wait for one idle probe after order2 confirmation to prove light probing resumed.
	if err := store.wait(ctx, func() bool {
		return store.counts().probe >= arrival.counts.probe+1
	}); err != nil {
		return fmt.Errorf("等待新单确认后恢复空闲轻探测超时: %w", err)
	}

	// Synchronize on the worker to verify the resumed idle probe triggered no redundant
	// queries, then tamper external proof for order2 while idle and enqueue order3:
	// HasPending must wake same-turn Get reconciliation, detect conflict, and block NextPending.
	var (
		beforeConflict      deliveryStoreCounts
		savesBeforeConflict deliverySaveStats
		order3              settlement.Delivery
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		beforeConflict = store.counts()
		savesBeforeConflict = rt.repo.saveStats()
		if err := verifyMemoryDeliveryState(
			u.Storage().EncodeClient().Items[deliveryPrimaryItemID],
			u.DeliveryReceipt,
			u.DeliveryPending,
			350,
			arrival.proof2,
			"新单确认后恢复空闲周期",
		); err != nil {
			return err
		}
		badProof := *arrival.proof2
		badProof.ActivationID = "foreign-probe-conflict"
		store.seedConflictingProof(arrival.order2, badProof)
		order3 = store.enqueue("tx-probe-3", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 400})
		return nil
	}); err != nil {
		return err
	}
	if beforeConflict.probe < arrival.counts.probe+1 || beforeConflict.get != arrival.counts.get ||
		beforeConflict.next != arrival.counts.next || beforeConflict.ack != arrival.counts.ack {
		return fmt.Errorf("新单确认后空闲周期发生重复重查询: after=%+v resumed=%+v", arrival.counts, beforeConflict)
	}
	if err := verifyIdleWindowSaves(arrival.saves, savesBeforeConflict, "新单确认后恢复空闲周期"); err != nil {
		return err
	}
	if err := store.wait(ctx, func() bool {
		return store.counts().get >= beforeConflict.get+2
	}); err != nil {
		return fmt.Errorf("等待空闲探测唤醒冲突复核超时: %w", err)
	}

	var (
		afterConflict      deliveryStoreCounts
		savesAfterConflict deliverySaveStats
	)
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		afterConflict = store.counts()
		savesAfterConflict = rt.repo.saveStats()
		return verifyMemoryDeliveryState(
			u.Storage().EncodeClient().Items[deliveryPrimaryItemID],
			u.DeliveryReceipt,
			u.DeliveryPending,
			350,
			arrival.proof2,
			"证明冲突阻断窗口",
		)
	}); err != nil {
		return err
	}
	if afterConflict.probe < beforeConflict.probe+1 || afterConflict.get < beforeConflict.get+2 ||
		afterConflict.next != beforeConflict.next || afterConflict.ack != beforeConflict.ack {
		return fmt.Errorf("空闲探测发现新单后冲突未阻断拉单: before=%+v after=%+v", beforeConflict, afterConflict)
	}
	if !store.isPending(order3) || store.isAcked(order3) {
		return fmt.Errorf("证明冲突期间待发订单状态异常: pending=%v acked=%v", store.isPending(order3), store.isAcked(order3))
	}
	if err := verifyIdleWindowSaves(savesBeforeConflict, savesAfterConflict, "证明冲突阻断窗口"); err != nil {
		return err
	}
	return verifyPersistedDeliveryState(rt.repo, 350, arrival.proof2, "证明冲突阻断窗口")
}

func deliveryFullInventoryRetention(ctx context.Context, scope string, out io.Writer) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)
	store := newMemoryDeliveryStore(scope)
	rt := newDeliveryRuntime(repo, store, nil)

	s, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-cap"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	runErr := verifyFullInventorySession(ctx, rt, s, store)
	s.Close()
	if err := finishPlayer(ctx, rt.mgr, runErr); err != nil {
		return err
	}
	if err := checkRelease(node, repoSnapshot{}, repo.Snapshot()); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "满仓整单预检保留与腾出容量后自动恢复核对通过。")
	return err
}

func verifyFullInventorySession(ctx context.Context, rt *deliveryRuntime, s *life.Session, store *memoryDeliveryStore) error {
	// Fill Steak (item 3, Max=100) to 95 so an order granting {1: 500, 3: 10} overflows item 3.
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		prize, err := gamedata.TryNewItemPrize(deliverySteakItemID, 85)
		if err != nil {
			return err
		}
		if err := rt.storage.Add(c.(core.Context), storagedo.WithItems(prize), storagedo.WithSilent(true)); err != nil {
			return err
		}
		c.ChangedImmediately()
		return nil
	}); err != nil {
		return err
	}

	orderBlocked := store.enqueue("tx-cap-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{
		deliveryPrimaryItemID: 500,
		deliverySteakItemID:   10,
	})
	orderBehind := store.enqueue("tx-cap-2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{
		deliveryPrimaryItemID: 200,
	})

	if _, err := callLogin(s, rt.users); err != nil {
		return err
	}
	beforeNext := store.counts().next
	if err := store.wait(ctx, func() bool {
		return store.counts().next >= beforeNext+2
	}); err != nil {
		return err
	}
	if store.isAcked(orderBlocked) || store.isAcked(orderBehind) {
		return errors.New("满仓阻塞期间订单被错误确认或越序发放")
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		items := c.(core.Context).User().Storage().EncodeClient().Items
		if items[deliveryPrimaryItemID] != 0 || items[deliverySteakItemID] != 95 {
			return fmt.Errorf("满仓订单出现部分发放或截断: item1=%d item3=%d", items[deliveryPrimaryItemID], items[deliverySteakItemID])
		}
		return nil
	}); err != nil {
		return err
	}

	// Consume 50 Steak (95 -> 45) to free capacity well below Max=100, then wait for real ticks.
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		costs, err := gamedata.TryNewCosts(map[int64]uint64{deliverySteakItemID: 50})
		if err != nil {
			return err
		}
		if err := rt.storage.Cost(c.(core.Context), costs); err != nil {
			return err
		}
		c.ChangedImmediately()
		return nil
	}); err != nil {
		return err
	}
	if err := store.wait(ctx, func() bool {
		return store.isAcked(orderBlocked) && store.isAcked(orderBehind)
	}); err != nil {
		return fmt.Errorf("腾出容量后等待整单重试恢复超时: %w", err)
	}
	reply, err := callLogin(s, rt.users)
	if err != nil {
		return err
	}
	items := reply.GetUser().GetStorage().GetItems()
	if items[deliveryPrimaryItemID] != 700 || items[deliverySteakItemID] < 55 || items[deliverySteakItemID] > 100 {
		return fmt.Errorf("容量恢复后整单余额异常: item1=%d item3=%d", items[deliveryPrimaryItemID], items[deliverySteakItemID])
	}
	return nil
}

func deliveryLegacyAndCorrupt(ctx context.Context, scope string, out io.Writer) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)

	// 1. Create a legacy save with delivery disabled (no payment_delivery_receipt field).
	legacyRT := newDeliveryRuntime(repo, nil, nil)
	s, err := legacyRT.mgr.Connect(demoGateContext(ctx, "delivery-legacy"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, legacyRT.mgr, err)
	}
	_, loginErr := callLogin(s, legacyRT.users)
	s.Close()
	if err := finishPlayer(ctx, legacyRT.mgr, loginErr); err != nil {
		return err
	}
	doc, err := repo.Doc()
	if err != nil {
		return err
	}
	if _, exists := doc[deliveryReceiptBSONKey]; exists {
		return errors.New("未启用兑现的旧档不应包含兑现证明字段")
	}

	// 2. Reload legacy save with delivery enabled and complete one order.
	store := newMemoryDeliveryStore(scope)
	order := store.enqueue("tx-legacy-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 100})
	rt := newDeliveryRuntime(repo, store, nil)
	s2, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-legacy-on"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	runErr := func() error {
		if _, err := callLogin(s2, rt.users); err != nil {
			return err
		}
		return store.wait(ctx, func() bool { return store.isAcked(order) })
	}()
	s2.Close()
	if err := finishPlayer(ctx, rt.mgr, runErr); err != nil {
		return err
	}

	// 3. Corrupt payment_delivery_receipt in persisted BSON and verify load is rejected.
	if err := repo.mutateDoc(func(d bson.M) {
		d[deliveryReceiptBSONKey] = "corrupt-receipt"
	}); err != nil {
		return err
	}
	badRT := newDeliveryRuntime(repo, store, nil)
	badSession, loadErr := badRT.mgr.Connect(demoGateContext(ctx, "delivery-corrupt"), demoUID, core.NewResponser(discardSend))
	if badSession != nil {
		badSession.Close()
	}
	stopErr := finishPlayer(ctx, badRT.mgr, nil)
	if loadErr == nil {
		return errors.New("损坏的兑现证明未被拒绝加载")
	}
	if stopErr != nil {
		return stopErr
	}
	_, err = fmt.Fprintln(out, "旧档向下兼容与损坏证明拒载核对通过。")
	return err
}

func deliverySaveUnknown(ctx context.Context, scope string, out io.Writer) error {
	if err := verifySaveUnknownCommitted(ctx, scope); err != nil {
		return err
	}
	if err := verifySaveUnknownUncommitted(ctx, scope); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "Save 未知结果（已落盘与未落盘）停写及重载对账核对通过。")
	return err
}

func verifySaveUnknownCommitted(ctx context.Context, scope string) error {
	node1 := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node1)
	store := newMemoryDeliveryStore(scope)
	// First establish version 1 cleanly so only the delivery Save fails unknown.
	rt1 := newDeliveryRuntime(repo, store, nil)
	s1, err := rt1.mgr.Connect(demoGateContext(ctx, "save-unk-c1"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt1.mgr, err)
	}
	order1 := store.enqueue("tx-save-unk-c1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 1000})
	order2 := store.enqueue("tx-save-unk-c2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 500})
	repo.setNextSaveFault(saveFaultUnknownCommitted)
	_, err = callLogin(s1, rt1.users)
	s1.Close()
	stopErr := finishPlayer(ctx, rt1.mgr, nil)
	if !errors.Is(err, ownership.ErrUnknown) && !errors.Is(stopErr, ownership.ErrUnknown) {
		return fmt.Errorf("Save 未知（已落盘）未触发停写退出: %w", errors.Join(err, stopErr))
	}
	if store.isAcked(order1) {
		return errors.New("Save 未知时不应提前确认订单")
	}

	// Takeover on fresh node: persisted snapshot already has order1 items + receipt; must ack without double-grant and advance to order2.
	node2 := newLocalNode(rand.Text())
	repo.handover(node1, node2)
	rt2 := newDeliveryRuntime(repo, store, nil)
	s2, err := rt2.mgr.Connect(demoGateContext(ctx, "save-unk-c2"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt2.mgr, err)
	}
	runErr := func() error {
		if _, err := callLogin(s2, rt2.users); err != nil {
			return err
		}
		if err := store.wait(ctx, func() bool {
			return store.isAcked(order1) && store.isAcked(order2)
		}); err != nil {
			return err
		}
		reply, err := callLogin(s2, rt2.users)
		if err != nil {
			return err
		}
		if got := reply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID]; got != 1500 {
			return fmt.Errorf("Save 未知（已落盘）重载后余额异常: got=%d want=1500", got)
		}
		return nil
	}()
	s2.Close()
	return finishPlayer(ctx, rt2.mgr, runErr)
}

func verifySaveUnknownUncommitted(ctx context.Context, scope string) error {
	node1 := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node1)
	store := newMemoryDeliveryStore(scope)
	rt1 := newDeliveryRuntime(repo, store, nil)
	s1, err := rt1.mgr.Connect(demoGateContext(ctx, "save-unk-u1"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt1.mgr, err)
	}
	order := store.enqueue("tx-save-unk-u1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 300})
	repo.setNextSaveFault(saveFaultUnknownUncommitted)
	_, err = callLogin(s1, rt1.users)
	s1.Close()
	stopErr := finishPlayer(ctx, rt1.mgr, nil)
	if !errors.Is(err, ownership.ErrUnknown) && !errors.Is(stopErr, ownership.ErrUnknown) {
		return fmt.Errorf("Save 未知（未落盘）未触发停写退出: %w", errors.Join(err, stopErr))
	}
	if store.isAcked(order) {
		return errors.New("Save 未知（未落盘）不应确认订单")
	}

	node2 := newLocalNode(rand.Text())
	repo.handover(node1, node2)
	rt2 := newDeliveryRuntime(repo, store, nil)
	s2, err := rt2.mgr.Connect(demoGateContext(ctx, "save-unk-u2"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt2.mgr, err)
	}
	runErr := func() error {
		if _, err := callLogin(s2, rt2.users); err != nil {
			return err
		}
		if err := store.wait(ctx, func() bool { return store.isAcked(order) }); err != nil {
			return err
		}
		reply, err := callLogin(s2, rt2.users)
		if err != nil {
			return err
		}
		if got := reply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID]; got != 300 {
			return fmt.Errorf("Save 未知（未落盘）重载后余额异常: got=%d want=300", got)
		}
		return nil
	}()
	s2.Close()
	return finishPlayer(ctx, rt2.mgr, runErr)
}

func deliveryAckUnknownAndTakeover(ctx context.Context, scope string, out io.Writer) error {
	if err := verifyAckUnknown(ctx, scope, ackFaultUnknownCommitted); err != nil {
		return err
	}
	if err := verifyAckUnknown(ctx, scope, ackFaultUnknownUncommitted); err != nil {
		return err
	}
	if err := verifyTakeoverAndLateAck(ctx, scope); err != nil {
		return err
	}
	if err := verifyConflictingProofBlocksAdvance(ctx, scope); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "Ack 未知重读、换主接管、旧主迟到 ack 与冲突阻断核对通过。")
	return err
}

func verifyAckUnknown(ctx context.Context, scope string, mode ackFaultMode) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)
	store := newMemoryDeliveryStore(scope)
	order1 := store.enqueue("tx-ack-unk-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 400})
	order2 := store.enqueue("tx-ack-unk-2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 200})

	rt := newDeliveryRuntime(repo, store, nil)
	s, err := rt.mgr.Connect(demoGateContext(ctx, "ack-unk"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	runErr := func() error {
		store.setNextAckFault(mode)
		if _, err := callLogin(s, rt.users); err != nil {
			return err
		}
		if err := store.wait(ctx, func() bool {
			return store.isAcked(order1) && store.isAcked(order2)
		}); err != nil {
			return err
		}
		if store.counts().get == 0 {
			return errors.New("Ack 结果未知后未通过 Get 重读核对")
		}
		reply, err := callLogin(s, rt.users)
		if err != nil {
			return err
		}
		if got := reply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID]; got != 600 {
			return fmt.Errorf("Ack 未知恢复后余额异常: got=%d want=600", got)
		}
		return nil
	}()
	s.Close()
	return finishPlayer(ctx, rt.mgr, runErr)
}

func verifyTakeoverAndLateAck(ctx context.Context, scope string) error {
	node1 := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node1)
	store := newMemoryDeliveryStore(scope)
	order1 := store.enqueue("tx-takeover-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 700})

	// Owner 1 delivers and durably persists order1's receipt, then retires before Ack completes.
	rt1 := newDeliveryRuntime(repo, store, nil)
	s1, err := rt1.mgr.Connect(demoGateContext(ctx, "takeover-1"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt1.mgr, err)
	}
	var oldProof *settlement.DeliveryProof
	if _, err := callLogin(s1, rt1.users); err != nil {
		s1.Close()
		return finishPlayer(ctx, rt1.mgr, err)
	}
	if err := s1.Call(func(c life.Context, _ *ownership.Window) error {
		oldProof = cloneDeliveryProof(c.(core.Context).User().DeliveryReceipt)
		return nil
	}); err != nil {
		s1.Close()
		return finishPlayer(ctx, rt1.mgr, err)
	}
	if oldProof == nil || oldProof.Epoch != 1 || oldProof.BootID != node1.BootID() {
		s1.Close()
		_ = finishPlayer(ctx, rt1.mgr, nil)
		return errors.New("旧主持久化证明缺失或代次异常")
	}

	// Simulate node1 losing ownership before acking: node1 is fenced, cannot accept new work.
	node2 := newLocalNode(rand.Text())
	repo.handover(node1, node2)
	if node1.Valid() {
		s1.Close()
		_ = finishPlayer(ctx, rt1.mgr, nil)
		return errors.New("旧主退场后仍有效")
	}
	if err := s1.Call(func(life.Context, *ownership.Window) error { return nil }); err == nil {
		s1.Close()
		_ = finishPlayer(ctx, rt1.mgr, nil)
		return errors.New("旧主失权后仍接受了新请求")
	}
	s1.Close()
	_ = finishPlayer(ctx, rt1.mgr, nil)

	// Enqueue order2, then let Owner 2 take over, inherit oldProof, ack order1, and advance to order2.
	order2 := store.enqueue("tx-takeover-2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 800})
	rt2 := newDeliveryRuntime(repo, store, nil)
	s2, err := rt2.mgr.Connect(demoGateContext(ctx, "takeover-2"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt2.mgr, err)
	}
	runErr := func() error {
		if _, err := callLogin(s2, rt2.users); err != nil {
			return err
		}
		if err := store.wait(ctx, func() bool {
			return store.isAcked(order1) && store.isAcked(order2)
		}); err != nil {
			return err
		}
		proof1 := store.ackedProof(order1)
		proof2 := store.ackedProof(order2)
		if !reflect.DeepEqual(proof1, oldProof) {
			return errors.New("新主接管未沿用旧主已落盘的原证明确认旧单")
		}
		if proof2 == nil || proof2.Epoch != 2 || proof2.BootID != node2.BootID() {
			return errors.New("新主新单证明代次或节点标识异常")
		}

		// Late Ack from Owner 1 for its own order1 is idempotent; trying to use Owner 1's identity on order2 is rejected.
		if err := store.Ack(ctx, *oldProof); err != nil {
			return fmt.Errorf("旧主迟到确认原单失败: %w", err)
		}
		forged := *oldProof
		forged.Order = cloneDeliveryOrder(order2)
		if err := store.Ack(ctx, forged); !errors.Is(err, settlement.ErrConflict) {
			return fmt.Errorf("旧主迟到提交未被阻断跨单覆盖: %w", err)
		}
		reply, err := callLogin(s2, rt2.users)
		if err != nil {
			return err
		}
		if got := reply.GetUser().GetStorage().GetItems()[deliveryPrimaryItemID]; got != 1500 {
			return fmt.Errorf("换主接管后余额异常: got=%d want=1500", got)
		}
		return nil
	}()
	s2.Close()
	return finishPlayer(ctx, rt2.mgr, runErr)
}

func verifyConflictingProofBlocksAdvance(ctx context.Context, scope string) error {
	node := newLocalNode(rand.Text())
	repo := newDeliveryUserRepo(node)
	store := newMemoryDeliveryStore(scope)
	order1 := store.enqueue("tx-conflict-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 111})

	rt := newDeliveryRuntime(repo, store, nil)
	s, err := rt.mgr.Connect(demoGateContext(ctx, "delivery-conflict"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return finishPlayer(ctx, rt.mgr, err)
	}
	runErr := func() error {
		if _, err := callLogin(s, rt.users); err != nil {
			return err
		}
		var receipt *settlement.DeliveryProof
		if err := s.Call(func(c life.Context, _ *ownership.Window) error {
			receipt = cloneDeliveryProof(c.(core.Context).User().DeliveryReceipt)
			return nil
		}); err != nil {
			return err
		}
		if receipt == nil {
			return errors.New("冲突测试未产生持久化证明")
		}
		bad := *receipt
		bad.ActivationID = "foreign-activation"
		store.seedConflictingProof(order1, bad)
		order2 := store.enqueue("tx-conflict-2", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 222})

		before := store.counts()
		if err := store.wait(ctx, func() bool {
			c := store.counts()
			return c.get+c.ack >= before.get+before.ack+2
		}); err != nil {
			return err
		}
		if store.isAcked(order2) {
			return errors.New("历史证明冲突时错误推进到了下一单")
		}
		return s.Call(func(c life.Context, _ *ownership.Window) error {
			if got := c.(core.Context).User().Storage().EncodeClient().Items[deliveryPrimaryItemID]; got != 111 {
				return fmt.Errorf("历史证明冲突时错误发放了下一单: got=%d want=111", got)
			}
			return nil
		})
	}()
	s.Close()
	return finishPlayer(ctx, rt.mgr, runErr)
}

func deliveryReadOnlyDiagnosis(scope string, out io.Writer) error {
	lookup := func(itemID int64) (uint64, bool) {
		item := gamedata.GetResourceItemData(itemID)
		if item == nil {
			return 0, false
		}
		return item.Max(), true
	}

	makeOrder := func(seq, uid int64, tx string, prize map[int64]uint64) settlement.Delivery {
		return settlement.Delivery{
			Scope:   scope,
			Store:   deliveryDemoStoreName,
			TransID: tx,
			UID:     uid,
			Seq:     seq,
			Product: deliveryProductGift,
			Cents:   deliveryPriceGift,
			Prize:   prize,
		}
	}

	laterGood := settlement.SnapshotDeliveryRow(makeOrder(102, demoUID, "tx-diag-later", map[int64]uint64{deliveryPrimaryItemID: 1000}), false, nil)
	if err := verifyBlockedHeadDiagnosis(scope, makeOrder, laterGood, lookup); err != nil {
		return err
	}
	if err := verifyDeliveredAndFallbackDiagnosis(scope, makeOrder, laterGood, lookup); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "只读异常订单诊断、证明核对与目录未知降级核对通过。"); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "DELIVERY_DIAG_OK")
	return err
}

func verifyBlockedHeadDiagnosis(
	scope string,
	makeOrder func(seq, uid int64, tx string, prize map[int64]uint64) settlement.Delivery,
	laterGood settlement.DeliveryRowSnapshot,
	lookup settlement.ItemMaxLookup,
) error {
	// 1. Poison head (exceeds item 3 max=100) must not mask later healthy pending order.
	poisonHead := settlement.SnapshotDeliveryRow(makeOrder(101, demoUID, "tx-diag-poison", map[int64]uint64{deliverySteakItemID: 101}), false, nil)
	rep := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 2, &poisonHead, &laterGood, true, lookup)
	if rep.Head == nil || rep.Head.Status != settlement.DeliveryDiagBlockedPrize || rep.Head.PrizeStatus != settlement.PrizeDiagExceedsItemMax || !rep.Head.Blocked {
		return fmt.Errorf("毒单队首诊断异常: %+v", rep.Head)
	}
	if rep.Order == nil || rep.Order.Status != settlement.DeliveryDiagBlockedBehindHead || !rep.Order.Blocked || !rep.Order.BlockedByHead || rep.Order.HeadSeq == nil || *rep.Order.HeadSeq != 101 {
		return fmt.Errorf("后单被挡诊断异常: %+v", rep.Order)
	}

	// 2. Corrupt head (including seq=0 before laterGood seq=102) must block later order without masking it.
	corruptHead := settlement.SnapshotDeliveryRow(makeOrder(0, demoUID, "tx-diag-corrupt", map[int64]uint64{deliveryPrimaryItemID: 10}), false, nil)
	corruptHead.Digest = "tampered"
	repCorrupt := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 2, &corruptHead, &laterGood, true, lookup)
	if repCorrupt.Head == nil || repCorrupt.Head.Seq == nil || *repCorrupt.Head.Seq != 0 || repCorrupt.Head.Status != settlement.DeliveryDiagCorruptRow || repCorrupt.Head.FrozenOK {
		return fmt.Errorf("损坏队首诊断异常: %+v", repCorrupt.Head)
	}
	if repCorrupt.Order == nil || !repCorrupt.Order.Found || !repCorrupt.Order.FrozenOK ||
		repCorrupt.Order.Status != settlement.DeliveryDiagBlockedBehindHead || !repCorrupt.Order.Blocked || !repCorrupt.Order.BlockedByHead ||
		repCorrupt.Order.HeadSeq == nil || *repCorrupt.Order.HeadSeq != 0 {
		return fmt.Errorf("损坏队首未正确阻断后单或遮挡后单诊断: %+v", repCorrupt.Order)
	}
	return nil
}

func verifyDeliveredAndFallbackDiagnosis(
	scope string,
	makeOrder func(seq, uid int64, tx string, prize map[int64]uint64) settlement.Delivery,
	laterGood settlement.DeliveryRowSnapshot,
	lookup settlement.ItemMaxLookup,
) error {
	// 3. Valid delivered proof survives missing catalog or catalog changes; invalid proof reports proof_conflict.
	deliveredOrder := makeOrder(104, demoUID, "tx-diag-done", map[int64]uint64{99999: 5})
	deliveredRow := settlement.SnapshotDeliveryRow(deliveredOrder, true, &settlement.DeliveryProof{
		Order:        deliveredOrder,
		Version:      5,
		Epoch:        2,
		BootID:       "diag-boot",
		ActivationID: "diag-act",
	})
	for _, cat := range []settlement.ItemMaxLookup{lookup, nil} {
		repDone := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 0, nil, &deliveredRow, true, cat)
		if repDone.Order == nil || repDone.Order.Status != settlement.DeliveryDiagDelivered || !repDone.Order.ProofValid || repDone.Order.ProofVersion != 5 || repDone.Order.ProofEpoch != 2 {
			return fmt.Errorf("已兑现有效证明诊断异常: %+v", repDone.Order)
		}
	}
	badProofRow := settlement.SnapshotDeliveryRow(deliveredOrder, true, nil)
	repBadProof := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 0, nil, &badProofRow, true, lookup)
	if repBadProof.Order == nil || repBadProof.Order.Status != settlement.DeliveryDiagProofConflict || repBadProof.Order.ProofValid {
		return fmt.Errorf("损坏证明诊断异常: %+v", repBadProof.Order)
	}

	// 4. Missing catalog reports catalog_checked=false & pending_catalog_unknown; cross-UID returns not_found.
	repNoCat := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 1, &laterGood, &laterGood, true, nil)
	if repNoCat.CatalogChecked || repNoCat.Order == nil || repNoCat.Order.Status != settlement.DeliveryDiagPendingCatalogUnknown {
		return fmt.Errorf("缺表目录未知诊断异常: %+v", repNoCat)
	}
	otherRow := settlement.SnapshotDeliveryRow(makeOrder(105, demoUID+1, "tx-diag-other", map[int64]uint64{deliveryPrimaryItemID: 10}), false, nil)
	repCross := settlement.DiagnoseDeliverySnapshot(demoUID, scope, 0, nil, &otherRow, true, lookup)
	if repCross.Order == nil || repCross.Order.Found || repCross.Order.Status != settlement.DeliveryDiagNotFound {
		return fmt.Errorf("跨 UID 诊断泄露: %+v", repCross.Order)
	}
	return nil
}
