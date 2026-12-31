package biz

import (
	"context"
	"encoding/json"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const offlineDeliveryBatchMax = 8

// SetTimerStore wires the optional persistent timer store, registers the
// offline payment delivery wakeup handler, and builds the per-player online
// next-due driver without changing Wire constructor signatures.
func (uc *UserUseCase) SetTimerStore(store timers.Store, reg *timers.Registry) {
	if uc == nil {
		return
	}
	if reg == nil {
		reg = timers.NewRegistry()
	}
	if _, exists := reg.Lookup(timers.KindPaymentDeliveryWakeup); !exists {
		reg.Register(timers.KindPaymentDeliveryWakeup, uc.handlePaymentDeliveryWakeup)
	}
	uc.timerStore = store
	uc.timerRegistry = reg
	if store != nil {
		uc.timerDriver = timers.NewPlayerDriver(store, reg, uc.log)
	} else {
		uc.timerDriver = nil
	}
}

func (uc *UserUseCase) handlePaymentDeliveryWakeup(ctx life.Context, _ timers.Task) (timers.Outcome, error) {
	delivered, err := uc.DeliverOfflineBatch(ctx.(core.Context), offlineDeliveryBatchMax)
	if err != nil {
		return timers.Defer(), err
	}
	if ctx.HasSession() {
		return timers.Complete(), nil
	}
	if delivered >= offlineDeliveryBatchMax {
		return timers.Reschedule(ctx.Now()), nil
	}
	return timers.Complete(), nil
}

// ScheduleTimer persists a timer task for uid and wakes the resident online
// player's next-due timer loop if attached.
func (uc *UserUseCase) ScheduleTimer(
	ctx context.Context,
	uid int64,
	kind, taskKey string,
	dueAt time.Time,
	payload json.RawMessage,
) (timers.Task, bool, error) {
	if uc == nil || uc.timerStore == nil {
		return timers.Task{}, false, timers.ErrInvalid
	}
	task, created, err := uc.timerStore.Schedule(ctx, timers.Task{
		Key: timers.Key{
			Scope:   uc.timerStore.Scope(),
			SID:     uc.timerStore.SID(),
			UID:     uid,
			Kind:    kind,
			TaskKey: taskKey,
		},
		DueAt:   dueAt,
		Payload: payload,
	})
	if err != nil {
		return timers.Task{}, false, err
	}
	if created && uc.timerDriver != nil {
		uc.timerDriver.Notify(uid)
	}
	return task, created, nil
}

// StartTimerScheduler constructs an offline SKIP LOCKED runner bound to this
// UserUseCase's manager, timer store, and handler registry.
func (uc *UserUseCase) StartTimerScheduler(node ownership.Node, cfg timers.RunnerConfig) *timers.Runner {
	if uc == nil || uc.mgr == nil || uc.timerStore == nil || uc.timerRegistry == nil {
		return nil
	}
	return timers.NewRunner(uc.timerStore, uc.mgr.Manager, node, uc.timerRegistry, cfg, uc.log)
}
