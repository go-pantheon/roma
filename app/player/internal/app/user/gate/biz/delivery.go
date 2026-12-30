package biz

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/startup"
)

const (
	deliveryOpenTimeout = 5 * time.Second
	deliveryRPCTimeout  = 2 * time.Second
)

// NewDeliveryStore opens the PostgreSQL payment delivery store when
// PANTHEON_PAYMENT_DELIVERY=1 is enabled in single-server mode, binding the
// scope to profile, color, and Mongo database name. When disabled (unset or 0),
// it returns (nil, nil). In multi-SID mode (PANTHEON_MULTI_SID=1, including
// SID 1), enabling automatic payment delivery is explicitly rejected.
func NewDeliveryStore(label *conf.Label, data *conf.Data, db *pg.DB) (settlement.DeliveryStore, error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	enabled, err := settlement.DeliveryEnabled()
	if err != nil {
		return nil, err
	}
	if multiSID {
		if enabled {
			return nil, fmt.Errorf("%w: automatic payment delivery is disabled in multi-SID mode", startup.ErrMultiSIDForbidden)
		}
		return nil, nil
	}
	if !enabled {
		return nil, nil
	}
	scope, err := settlement.DeliveryScope(label.GetProfile(), label.GetColor(), data.GetMongo().GetDatabase())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), deliveryOpenTimeout)
	defer cancel()
	return settlement.OpenDelivery(ctx, db, scope)
}

// ProvideUserUseCase builds UserUseCase via the original constructor and wires
// the optional payment delivery store before startup.
func ProvideUserUseCase(
	mgr *core.Manager,
	do *domain.UserDomain,
	storageDo *storagedo.StorageDomain,
	logger *slog.Logger,
	store settlement.DeliveryStore,
) *UserUseCase {
	uc := NewUserUseCase(mgr, do, storageDo, logger)
	uc.SetDeliveryStore(store)
	return uc
}

// SetDeliveryStore configures automatic payment delivery after construction
// and before workers begin serving. Passing nil disables delivery.
func (uc *UserUseCase) SetDeliveryStore(s settlement.DeliveryStore) {
	uc.delivery = s
}

func (uc *UserUseCase) deliverTick(ctx core.Context) error {
	return uc.deliverPayment(ctx, true)
}

func deliveryOwnerValid(user *userobj.User) bool {
	return user != nil && user.DeliveryValid != nil && user.DeliveryValid()
}

func cloneDelivery(d *settlement.Delivery) *settlement.Delivery {
	if d == nil {
		return nil
	}
	cp := cloneDeliveryVal(*d)
	return &cp
}

func cloneDeliveryVal(d settlement.Delivery) settlement.Delivery {
	d.Prize = maps.Clone(d.Prize)
	return d
}

func cloneDeliveryProof(p settlement.DeliveryProof) settlement.DeliveryProof {
	p.Order = cloneDeliveryVal(p.Order)
	return p
}

func cloneDeliveryProofPtr(p *settlement.DeliveryProof) *settlement.DeliveryProof {
	if p == nil {
		return nil
	}
	cp := cloneDeliveryProof(*p)
	return &cp
}

func hasConfirmedReceipt(user *userobj.User) bool {
	return user != nil &&
		user.DeliveryReceipt != nil &&
		user.DeliveryConfirmed != nil &&
		reflect.DeepEqual(*user.DeliveryConfirmed, *user.DeliveryReceipt)
}

func sameDeliveryKey(a, b settlement.Delivery) bool {
	return a.Scope == b.Scope && a.Store == b.Store && a.TransID == b.TransID
}

func (uc *UserUseCase) warnDelivery(msg string, err error) {
	if uc == nil || uc.log == nil {
		return
	}
	if err != nil {
		uc.log.Warn(msg, "kind", sli.ClassifyError(err))
		return
	}
	uc.log.Warn(msg)
}

func (uc *UserUseCase) getDelivery(ctx context.Context, order settlement.Delivery) (*settlement.DeliveryProof, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, deliveryRPCTimeout)
	defer cancel()
	return uc.delivery.Get(rpcCtx, cloneDeliveryVal(order))
}

func (uc *UserUseCase) ackDelivery(ctx context.Context, proof settlement.DeliveryProof) error {
	rpcCtx, cancel := context.WithTimeout(ctx, deliveryRPCTimeout)
	defer cancel()
	return uc.delivery.Ack(rpcCtx, cloneDeliveryProof(proof))
}

func (uc *UserUseCase) nextPendingDelivery(ctx context.Context, uid int64) (*settlement.Delivery, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, deliveryRPCTimeout)
	defer cancel()
	return uc.delivery.NextPending(rpcCtx, uid)
}

func (uc *UserUseCase) hasPendingDelivery(ctx context.Context, probe settlement.PendingProbe, uid int64) (bool, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, deliveryRPCTimeout)
	defer cancel()
	return probe.HasPending(rpcCtx, uid)
}

// deliverPayment executes at most one delivery step for the current player
// inside the single-key worker loop:
//  1. Verify any durable DeliveryReceipt is confirmed acked in PG (acking with
//     that immutable proof if still pending; re-reading PG on unknown ack).
//     On online ticks after an in-activation receipt is already confirmed, when
//     the store provides PendingProbe, run a single lightweight HasPending probe
//     first; only if a pending row exists does the same turn re-run Get against
//     the stored receipt before fetching the next order.
//  2. Fetch at most one pending order for user.ID, precheck all items, silently
//     apply atomically, record DeliveryPending, and mark ChangedImmediately so
//     the worker's existing checkpoint commits inventory and proof together.
func (uc *UserUseCase) deliverPayment(ctx core.Context, fromTick bool) error {
	if uc == nil || uc.delivery == nil {
		return nil
	}
	user := ctx.User()
	if user == nil || user.ID <= 0 {
		return nil
	}
	if !deliveryOwnerValid(user) {
		return ownership.ErrFenced
	}
	if ctx.Err() != nil {
		return nil
	}
	// Never overwrite an in-memory delivery awaiting its CAS checkpoint.
	if user.DeliveryPending != nil {
		return nil
	}

	lastOrder, proceed, err := uc.prepareDeliveryReceipt(ctx, user, fromTick)
	if err != nil || !proceed {
		return err
	}

	if !deliveryOwnerValid(user) {
		return ownership.ErrFenced
	}
	if ctx.Err() != nil {
		return nil
	}
	order, err := uc.nextPendingDelivery(ctx, user.ID)
	if err != nil {
		uc.warnDelivery("payment delivery fetch failed", err)
		return nil
	}
	if order == nil {
		return nil
	}
	if !order.Valid() || order.Scope != uc.delivery.Scope() || order.UID != user.ID {
		uc.warnDelivery("payment delivery order invalid", nil)
		return nil
	}
	if lastOrder != nil && sameDeliveryKey(*order, *lastOrder) {
		uc.warnDelivery("payment delivery duplicate order skipped", nil)
		return nil
	}
	if !deliveryOwnerValid(user) {
		return ownership.ErrFenced
	}

	if !applyDeliveryPrize(user.Storage(), order.Prize, ctx.Now) {
		return nil
	}

	user.DeliveryPending = cloneDelivery(order)
	ctx.ChangedImmediately(storageobj.ModuleKey)
	return nil
}

func (uc *UserUseCase) prepareDeliveryReceipt(
	ctx core.Context,
	user *userobj.User,
	fromTick bool,
) (*settlement.Delivery, bool, error) {
	if user.DeliveryReceipt == nil {
		return nil, true, nil
	}
	if fromTick && hasConfirmedReceipt(user) {
		if probe, ok := uc.delivery.(settlement.PendingProbe); ok {
			if !deliveryOwnerValid(user) {
				return nil, false, ownership.ErrFenced
			}
			hasPending, err := uc.hasPendingDelivery(ctx, probe, user.ID)
			if err != nil {
				uc.warnDelivery("payment delivery probe failed", err)
				return nil, false, nil
			}
			if !hasPending {
				return nil, false, nil
			}
			if !deliveryOwnerValid(user) {
				return nil, false, ownership.ErrFenced
			}
			if ctx.Err() != nil {
				return nil, false, nil
			}
		}
	}

	confirmed, err := uc.confirmReceipt(ctx, user)
	if err != nil {
		return nil, false, err
	}
	if !confirmed {
		user.DeliveryConfirmed = nil
		return nil, false, nil
	}
	user.DeliveryConfirmed = cloneDeliveryProofPtr(user.DeliveryReceipt)
	return &user.DeliveryReceipt.Order, true, nil
}

func (uc *UserUseCase) confirmReceipt(ctx core.Context, user *userobj.User) (bool, error) {
	receipt := cloneDeliveryProof(*user.DeliveryReceipt)
	if !receipt.Valid() || receipt.Order.Scope != uc.delivery.Scope() || receipt.Order.UID != user.ID {
		uc.warnDelivery("payment delivery receipt invalid", nil)
		return false, nil
	}
	if !deliveryOwnerValid(user) {
		return false, ownership.ErrFenced
	}

	acked, err := uc.getDelivery(ctx, receipt.Order)
	if err != nil {
		uc.warnDelivery("payment delivery check failed", err)
		return false, nil
	}
	if acked != nil {
		if !reflect.DeepEqual(*acked, receipt) {
			uc.warnDelivery("payment delivery proof conflict", nil)
			return false, nil
		}
		return true, nil
	}

	if !deliveryOwnerValid(user) {
		return false, ownership.ErrFenced
	}
	ackErr := uc.ackDelivery(ctx, receipt)
	if ackErr == nil {
		return true, nil
	}

	// Ack outcome unknown: re-read PG before deciding whether the order is confirmed.
	if !deliveryOwnerValid(user) {
		return false, ownership.ErrFenced
	}
	recheck, readErr := uc.getDelivery(ctx, receipt.Order)
	if readErr == nil && recheck != nil && reflect.DeepEqual(*recheck, receipt) {
		return true, nil
	}
	uc.warnDelivery("payment delivery ack unconfirmed", ackErr)
	return false, nil
}

type deliveryPrizeEntry struct {
	id     int64
	data   *gamedata.ResourceItemData
	amount uint64
}

// applyDeliveryPrize prechecks every item against gamedata and remaining
// capacity before mutating storage silently. Invalid items or any overflow keep
// the whole order pending with zero partial grant, zero truncation, and zero push.
func applyDeliveryPrize(storage *storageobj.Storage, prize map[int64]uint64, now func() time.Time) bool {
	if storage == nil || len(prize) == 0 {
		return false
	}
	ids := slices.Sorted(maps.Keys(prize))
	entries := make([]deliveryPrizeEntry, 0, len(ids))
	for _, id := range ids {
		amount := prize[id]
		if id <= 0 || amount == 0 || amount > math.MaxInt64 {
			return false
		}
		data := gamedata.GetResourceItemData(id)
		if data == nil {
			return false
		}
		maxAmt := data.Max()
		var current uint64
		if existing := storage.Items[id]; existing != nil {
			current = existing.Amount()
		}
		if current > maxAmt || amount > maxAmt-current {
			return false
		}
		entries = append(entries, deliveryPrizeEntry{id: id, data: data, amount: amount})
	}

	at := now()
	staged := &storageobj.Storage{
		Items:         make(map[int64]*storageobj.ItemInfo, len(entries)),
		RecoveryInfos: make(map[int64]*storageobj.RecoveryInfo),
	}
	for _, e := range entries {
		if existing := storage.Items[e.id]; existing != nil {
			staged.Items[e.id] = storageobj.NewItemInfo(existing.Data(), existing.Amount())
		}
		if err := staged.AddItemAt(e.data, e.amount, at); err != nil {
			return false
		}
	}

	maps.Copy(storage.Items, staged.Items)
	for id, rec := range staged.RecoveryInfos {
		if _, exists := storage.RecoveryInfos[id]; !exists {
			storage.RecoveryInfos[id] = rec
		}
	}
	return true
}
