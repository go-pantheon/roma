package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const offlineDeliveryBatchMax = 8

// ProvideTimerStore opens the PostgreSQL persistent timer store when either
// PANTHEON_TIMERS=1 or PANTHEON_PAYMENT_DELIVERY=1 is enabled.
func ProvideTimerStore(label *conf.Label, data *conf.Data, db *pg.DB, sid startup.ServerID) (timers.Store, error) {
	cfg, err := startup.LoadRuntimeConfigFromEnv()
	if err != nil {
		return nil, err
	}
	timersEnabled, err := resolveTimersEnabled(os.LookupEnv)
	if err != nil {
		return nil, err
	}
	if !timersEnabled && !cfg.PaymentDelivery {
		return nil, nil
	}
	scope, err := settlement.DeliveryScope(label.GetProfile(), label.GetColor(), data.GetMongo().GetDatabase())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), deliveryOpenTimeout)
	defer cancel()
	return timers.Open(ctx, db, scope, sid.Int64())
}

func resolveTimersEnabled(lookup func(string) (string, bool)) (bool, error) {
	raw, ok := lookup(startup.EnvTimers)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s: must be unset, 0, or 1", startup.EnvTimers)
}

// ProvideUserUseCaseWithTimers builds UserUseCase, wires optional payment
// delivery and persistent timers, and starts a cancellable background timer
// runner when timerStore is non-nil.
func ProvideUserUseCaseWithTimers(
	mgr *core.Manager,
	do *domain.UserDomain,
	storageDo *storagedo.StorageDomain,
	logger *slog.Logger,
	store settlement.DeliveryStore,
	timerStore timers.Store,
	node ownership.Node,
) (*UserUseCase, func()) {
	uc := ProvideUserUseCase(mgr, do, storageDo, logger, store)
	if timerStore == nil {
		return uc, func() {}
	}
	uc.SetTimerStore(timerStore, nil)
	runner := uc.StartTimerScheduler(node, timers.RunnerConfig{})
	if runner == nil {
		return uc, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runner.Run(ctx)
	}()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	return uc, cleanup
}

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
