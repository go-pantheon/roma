package biz

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

func TestOfflineDeliveryWakeupDrainsNewOrdersAndYieldsToLogin(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
	require.NoError(t, err)

	makeOrders := func() []settlement.Delivery {
		return []settlement.Delivery{
			testDeliveryOrder(scope, "tx-wk-1", 17, 1, 1, 99, map[int64]uint64{1: 1000}),
			testDeliveryOrder(scope, "tx-wk-2", 17, 2, 1, 99, map[int64]uint64{1: 2000}),
			testDeliveryOrder(scope, "tx-wk-3", 17, 3, 1, 99, map[int64]uint64{1: 3000}),
		}
	}

	t.Run("offline_runner_drains_3_orders_in_single_activation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			deliveryStore := newMemoryDeliveryStore(scope, makeOrders()...)
			timerStore := timers.NewMemoryStore(scope, 5)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node := new(loginNode)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()

			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), deliveryStore)
			uc.SetTimerStore(timerStore, nil)

			_, created, err := uc.ScheduleTimer(t.Context(), 17, timers.KindPaymentDeliveryWakeup, "AppleAppStore:tx-wk-1", time.Now().UTC().Add(-time.Second), nil)
			require.NoError(t, err)
			require.True(t, created)

			runner := uc.StartTimerScheduler(node, timers.RunnerConfig{BatchSize: 8, Concurrency: 1})
			handled, err := runner.RunOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, handled)

			acq, saves, rel := repo.lifecycleCounts()
			_, acks, _ := deliveryStore.callCounts()
			require.Equal(t, 1, acq)
			require.Equal(t, 3, saves)
			require.Equal(t, 1, rel)
			require.Equal(t, 3, acks)

			task, err := timerStore.Get(t.Context(), 17, timers.KindPaymentDeliveryWakeup, "AppleAppStore:tx-wk-1")
			require.NoError(t, err)
			require.Equal(t, timers.StateDone, task.State)

			// Subsequent login sees exact balance 6000 with zero double-grant.
			gateCtx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			session, err := mgr.Connect(gateCtx, 17, new(pushRecorder))
			require.NoError(t, err)
			var sc *climsg.SCLogin
			require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
				sc, err = uc.Login(c.(core.Context), &climsg.CSLogin{})
				return err
			}))
			require.Equal(t, uint64(6000), sc.User.Storage.Items[1])
			session.Close()
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})

	t.Run("mid_batch_connect_yields_without_release", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			deliveryStore := newMemoryDeliveryStore(scope, makeOrders()...)
			timerStore := timers.NewMemoryStore(scope, 5)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node := new(loginNode)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()

			order1Entered := make(chan struct{})
			resume := make(chan struct{})
			wrapped := &hookNextStore{
				memoryDeliveryStore: deliveryStore,
				onFirstNext: func() {
					close(order1Entered)
					<-resume
				},
			}
			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), wrapped)
			uc.SetTimerStore(timerStore, nil)

			_, _, err := uc.ScheduleTimer(t.Context(), 17, timers.KindPaymentDeliveryWakeup, "AppleAppStore:tx-wk-1", time.Now().UTC().Add(-time.Second), nil)
			require.NoError(t, err)

			runner := uc.StartTimerScheduler(node, timers.RunnerConfig{BatchSize: 8, Concurrency: 1})
			runDone := make(chan error, 1)
			go func() {
				_, rerr := runner.RunOnce(t.Context())
				runDone <- rerr
			}()

			<-order1Entered
			gateCtx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			session, err := mgr.Connect(gateCtx, 17, new(pushRecorder))
			require.NoError(t, err)
			close(resume)

			require.NoError(t, <-runDone)
			acq, saves, rel := repo.lifecycleCounts()
			require.Equal(t, 1, acq)
			require.Equal(t, 1, saves)
			require.Equal(t, 0, rel)
			require.True(t, session.Valid())

			for range 4 {
				time.Sleep(time.Second)
				synctest.Wait()
			}
			for _, id := range []string{"tx-wk-1", "tx-wk-2", "tx-wk-3"} {
				_, ok := deliveryStore.isAcked(id)
				require.True(t, ok)
			}
			session.Close()
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})

	t.Run("no_historical_order_backfill", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			deliveryStore := newMemoryDeliveryStore(scope) // empty: old order never queued
			timerStore := timers.NewMemoryStore(scope, 5)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node := new(loginNode)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()

			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), deliveryStore)
			uc.SetTimerStore(timerStore, nil)
			_, _, err := uc.ScheduleTimer(t.Context(), 17, timers.KindPaymentDeliveryWakeup, "AppleAppStore:old-untracked", time.Now().UTC().Add(-time.Second), nil)
			require.NoError(t, err)

			runner := uc.StartTimerScheduler(node, timers.RunnerConfig{BatchSize: 8, Concurrency: 1})
			handled, err := runner.RunOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, handled)
			_, saves, _ := repo.lifecycleCounts()
			require.Zero(t, saves)
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})
}
