package biz

import (
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/ownership"
)

// DeliverOfflineBatch drains up to maxOrders pending payment deliveries inside
// a single worker activation, committing each order via ctx.Checkpoint() before
// confirming and advancing to the next order. If an online session attaches
// mid-batch, it yields early so the live session takes over seamlessly.
func (uc *UserUseCase) DeliverOfflineBatch(ctx core.Context, maxOrders int) (int, error) {
	if uc == nil || uc.delivery == nil || maxOrders <= 0 {
		return 0, nil
	}
	user := ctx.User()
	if user == nil || user.ID <= 0 {
		return 0, nil
	}

	delivered := 0
	for delivered < maxOrders {
		if err := uc.deliverPayment(ctx, false); err != nil {
			return delivered, err
		}
		if user.DeliveryPending == nil {
			// No more pending orders (or head blocked by poison/capacity/conflict).
			return delivered, nil
		}
		if err := ctx.Checkpoint(); err != nil {
			return delivered, err
		}
		delivered++
		if ctx.HasSession() || ctx.Err() != nil {
			return delivered, nil
		}
	}

	// Final confirm+ack for the last committed order in this batch so it does
	// not wait for another wakeup just to ack PG.
	if !deliveryOwnerValid(user) {
		return delivered, ownership.ErrFenced
	}
	if _, _, err := uc.prepareDeliveryReceipt(ctx, user, false); err != nil {
		return delivered, err
	}
	return delivered, nil
}
