package biz

import (
	"context"
	"reflect"
	"time"

	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type deliveryAsyncOutcome struct {
	noop             bool
	fenced           bool
	clearConfirmed   bool
	receiptConfirmed bool
	order            *settlement.Delivery
}

func (uc *UserUseCase) deliverTickAsync(ctx core.Context) error { //nolint:gocognit // coordinates async singleflight delivery lifecycle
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
	if user.DeliveryPending != nil {
		return nil
	}
	if !user.DeliveryInFlight.CompareAndSwap(false, true) {
		return nil
	}

	uid := user.ID
	ownerValid := user.DeliveryValid
	snapReceipt := cloneDeliveryProofPtr(user.DeliveryReceipt)
	snapConfirmed := hasConfirmedReceipt(user)
	workerDone := ctx.WorkerDone()

	go func() {
		rpcBase, cancel := context.WithCancel(ctx)
		if workerDone != nil {
			stopWatch := make(chan struct{})
			defer close(stopWatch)
			go func() {
				select {
				case <-workerDone:
					cancel()
				case <-stopWatch:
				}
			}()
		}
		defer cancel()

		outcome := uc.fetchDeliveryOffActor(rpcBase, uid, ownerValid, snapReceipt, snapConfirmed)
		if outcome.noop {
			user.DeliveryInFlight.Store(false)
			return
		}
		if outcome.fenced {
			if err := ctx.EmitEventFunc(func(ec life.Context) error {
				defer ec.(core.Context).User().DeliveryInFlight.Store(false)
				if !deliveryOwnerValid(ec.(core.Context).User()) {
					return ownership.ErrFenced
				}
				return nil
			}); err != nil {
				user.DeliveryInFlight.Store(false)
			}
			return
		}

		err := ctx.EmitEventFunc(func(ec life.Context) error {
			c := ec.(core.Context)
			u := c.User()
			defer u.DeliveryInFlight.Store(false)

			if !deliveryOwnerValid(u) {
				return ownership.ErrFenced
			}
			if u.DeliveryPending != nil {
				return nil
			}
			if !reflect.DeepEqual(u.DeliveryReceipt, snapReceipt) {
				return nil
			}
			if outcome.clearConfirmed {
				u.DeliveryConfirmed = nil
				return nil
			}
			if outcome.receiptConfirmed && u.DeliveryReceipt != nil {
				u.DeliveryConfirmed = cloneDeliveryProofPtr(u.DeliveryReceipt)
			}
			if outcome.order == nil {
				return nil
			}
			if u.DeliveryReceipt != nil && sameDeliveryKey(*outcome.order, u.DeliveryReceipt.Order) {
				uc.warnDelivery("payment delivery duplicate order skipped", nil)
				return nil
			}
			if !deliveryOwnerValid(u) {
				return ownership.ErrFenced
			}
			if reason := applyDeliveryPrize(u.Storage(), outcome.order.Prize, c.Now); reason != deliveryBlockNone {
				uc.recordDeliveryBlocked(u, *outcome.order, reason, c.Now())
				return nil
			}
			u.DeliveryBlockKey = ""
			u.DeliveryBlockLoggedAt = time.Time{}
			u.DeliveryPending = cloneDelivery(outcome.order)
			c.ChangedImmediately(storageobj.ModuleKey)
			return nil
		})
		if err != nil {
			user.DeliveryInFlight.Store(false)
		}
	}()

	return nil
}

func (uc *UserUseCase) fetchDeliveryOffActor( //nolint:gocognit,gocyclo // off-actor PG fetch with 3x owner fencing checks
	ctx context.Context,
	uid int64,
	ownerValid func() bool,
	snapReceipt *settlement.DeliveryProof,
	snapConfirmed bool,
) deliveryAsyncOutcome {
	var (
		lastOrder        *settlement.Delivery
		receiptConfirmed bool
	)

	if snapReceipt != nil {
		if snapConfirmed {
			if probe, ok := uc.delivery.(settlement.PendingProbe); ok {
				if !ownerValid() {
					return deliveryAsyncOutcome{fenced: true}
				}
				hasPending, err := uc.hasPendingDelivery(ctx, probe, uid)
				if err != nil {
					uc.warnDelivery("payment delivery probe failed", err)
					return deliveryAsyncOutcome{noop: true}
				}
				if !hasPending {
					return deliveryAsyncOutcome{noop: true}
				}
				if !ownerValid() {
					return deliveryAsyncOutcome{fenced: true}
				}
				if ctx.Err() != nil {
					return deliveryAsyncOutcome{noop: true}
				}
			}
		}

		confirmed, fenced := uc.confirmReceiptOffActor(ctx, uid, ownerValid, *snapReceipt)
		if fenced {
			return deliveryAsyncOutcome{fenced: true}
		}
		if !confirmed {
			return deliveryAsyncOutcome{clearConfirmed: true}
		}
		receiptConfirmed = true
		lastOrder = &snapReceipt.Order
	}

	if !ownerValid() {
		return deliveryAsyncOutcome{fenced: true}
	}
	if ctx.Err() != nil {
		if receiptConfirmed && !snapConfirmed {
			return deliveryAsyncOutcome{receiptConfirmed: true}
		}
		return deliveryAsyncOutcome{noop: true}
	}

	order, err := uc.nextPendingDelivery(ctx, uid)
	if err != nil {
		uc.warnDelivery("payment delivery fetch failed", err)
		if receiptConfirmed && !snapConfirmed {
			return deliveryAsyncOutcome{receiptConfirmed: true}
		}
		return deliveryAsyncOutcome{noop: true}
	}
	if order == nil {
		if receiptConfirmed && !snapConfirmed {
			return deliveryAsyncOutcome{receiptConfirmed: true}
		}
		return deliveryAsyncOutcome{noop: true}
	}
	if !order.Valid() || order.Scope != uc.delivery.Scope() || order.UID != uid {
		uc.warnDelivery("payment delivery order invalid", nil)
		if receiptConfirmed && !snapConfirmed {
			return deliveryAsyncOutcome{receiptConfirmed: true}
		}
		return deliveryAsyncOutcome{noop: true}
	}
	if lastOrder != nil && sameDeliveryKey(*order, *lastOrder) {
		uc.warnDelivery("payment delivery duplicate order skipped", nil)
		if receiptConfirmed && !snapConfirmed {
			return deliveryAsyncOutcome{receiptConfirmed: true}
		}
		return deliveryAsyncOutcome{noop: true}
	}
	if !ownerValid() {
		return deliveryAsyncOutcome{fenced: true}
	}
	return deliveryAsyncOutcome{
		receiptConfirmed: receiptConfirmed,
		order:            cloneDelivery(order),
	}
}

func (uc *UserUseCase) confirmReceiptOffActor(
	ctx context.Context,
	uid int64,
	ownerValid func() bool,
	receipt settlement.DeliveryProof,
) (confirmed bool, fenced bool) {
	receipt = cloneDeliveryProof(receipt)
	if !receipt.Valid() || receipt.Order.Scope != uc.delivery.Scope() || receipt.Order.UID != uid {
		uc.warnDelivery("payment delivery receipt invalid", nil)
		return false, false
	}
	if !ownerValid() {
		return false, true
	}

	acked, err := uc.getDelivery(ctx, receipt.Order)
	if err != nil {
		uc.warnDelivery("payment delivery check failed", err)
		return false, false
	}
	if acked != nil {
		if !reflect.DeepEqual(*acked, receipt) {
			uc.warnDelivery("payment delivery proof conflict", nil)
			return false, false
		}
		return true, false
	}

	if !ownerValid() {
		return false, true
	}
	ackErr := uc.ackDelivery(ctx, receipt)
	if ackErr == nil {
		return true, false
	}

	if !ownerValid() {
		return false, true
	}
	recheck, readErr := uc.getDelivery(ctx, receipt.Order)
	if readErr == nil && recheck != nil && reflect.DeepEqual(*recheck, receipt) {
		return true, false
	}
	uc.warnDelivery("payment delivery ack unconfirmed", ackErr)
	return false, false
}
