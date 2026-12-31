package biz

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type countingUserRepo struct {
	*memoryUserRepo
	cntMu    sync.Mutex
	acquires int
	releases int
}

func (r *countingUserRepo) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	r.cntMu.Lock()
	r.acquires++
	r.cntMu.Unlock()
	return r.memoryUserRepo.Acquire(ctx, id, create)
}

func (r *countingUserRepo) Release(ctx context.Context, id int64, token ownership.Token, version int64) error {
	r.cntMu.Lock()
	r.releases++
	r.cntMu.Unlock()
	return r.memoryUserRepo.Release(ctx, id, token, version)
}

func (r *countingUserRepo) lifecycleCounts() (acquires, saves, releases int) {
	r.cntMu.Lock()
	defer r.cntMu.Unlock()
	return r.acquires, r.saveCount(), r.releases
}

func svcOfflineCtx(t *testing.T, uid int64) context.Context {
	t.Helper()
	return xcontext.AppendToServerContext(
		t.Context(),
		xcontext.CtxStatus, intrav1.OnlineStatus_ONLINE_STATUS_SVC.String(),
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, "5",
	)
}

func TestOfflineWakeupMultiOrderBatch(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
	require.NoError(t, err)

	makeOrders := func() []settlement.Delivery {
		return []settlement.Delivery{
			testDeliveryOrder(scope, "tx-off-1", 17, 1, 1, 99, map[int64]uint64{1: 1000}),
			testDeliveryOrder(scope, "tx-off-2", 17, 2, 1, 99, map[int64]uint64{1: 2000}),
			testDeliveryOrder(scope, "tx-off-3", 17, 3, 1, 99, map[int64]uint64{1: 3000}),
		}
	}

	t.Run("single_Execute_multi_round_Checkpoint", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newMemoryDeliveryStore(scope, makeOrders()...)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node := new(loginNode)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()
			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

			var delivered int
			err := mgr.Execute(svcOfflineCtx(t, 17), 17, new(pushRecorder), func(c life.Context) error {
				var derr error
				delivered, derr = uc.DeliverOfflineBatch(c.(core.Context), 8)
				return derr
			})
			require.NoError(t, err)
			require.Equal(t, 3, delivered)

			acq, saves, rel := repo.lifecycleCounts()
			_, acks, _ := store.callCounts()
			require.Equal(t, 1, acq)
			require.Equal(t, 3, saves)
			require.Equal(t, 1, rel)
			require.Equal(t, 3, acks)
			for _, id := range []string{"tx-off-1", "tx-off-2", "tx-off-3"} {
				_, ok := store.isAcked(id)
				require.True(t, ok)
			}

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

	t.Run("mid_batch_save_unknown_aborts_without_retry_and_takeover_recovers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newMemoryDeliveryStore(scope, makeOrders()...)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node1 := new(loginNode)
			mgr1, stop1 := core.NewManagerWithSID(slog.Default(), node1, users, startup.ServerID(5))
			defer stop1()
			uc1 := ProvideUserUseCase(mgr1, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

			store.onGet = func() {
				repo.mu.Lock()
				if repo.saves == 1 {
					repo.loseReplyOnSave = true
				}
				repo.mu.Unlock()
			}

			err := mgr1.Execute(svcOfflineCtx(t, 17), 17, new(pushRecorder), func(c life.Context) error {
				_, derr := uc1.DeliverOfflineBatch(c.(core.Context), 8)
				return derr
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			acq1, saves1, rel1 := repo.lifecycleCounts()
			require.Equal(t, 1, acq1)
			require.Equal(t, 2, saves1)
			require.Equal(t, 0, rel1)
			_, acked1 := store.isAcked("tx-off-1")
			_, acked2 := store.isAcked("tx-off-2")
			require.True(t, acked1)
			require.False(t, acked2)

			store.onGet = nil
			repo.switchOwner(2, "boot-2", "act-2")
			node2 := new(loginNode)
			mgr2, stop2 := core.NewManagerWithSID(slog.Default(), node2, users, startup.ServerID(5))
			defer stop2()
			uc2 := ProvideUserUseCase(mgr2, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

			var delivered2 int
			err = mgr2.Execute(svcOfflineCtx(t, 17), 17, new(pushRecorder), func(c life.Context) error {
				var derr error
				delivered2, derr = uc2.DeliverOfflineBatch(c.(core.Context), 8)
				return derr
			})
			require.NoError(t, err)
			require.Equal(t, 1, delivered2)

			proof2, acked2 := store.isAcked("tx-off-2")
			require.True(t, acked2)
			require.Equal(t, "boot-1", proof2.BootID)
			proof3, acked3 := store.isAcked("tx-off-3")
			require.True(t, acked3)
			require.Equal(t, "boot-2", proof3.BootID)

			gateCtx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			session, err := mgr2.Connect(gateCtx, 17, new(pushRecorder))
			require.NoError(t, err)
			var sc *climsg.SCLogin
			require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
				sc, err = uc2.Login(c.(core.Context), &climsg.CSLogin{})
				return err
			}))
			require.Equal(t, uint64(6000), sc.User.Storage.Items[1])
			session.Close()
			require.NoError(t, mgr2.Stop(t.Context()))
		})
	})

	t.Run("yields_when_player_connects_mid_batch", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newMemoryDeliveryStore(scope, makeOrders()...)
			repo := &countingUserRepo{memoryUserRepo: newMemoryUserRepo(t, 17, nil)}
			users := domain.NewUserDomain(repo)
			node := new(loginNode)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()
			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)

			order1Entered := make(chan struct{})
			resume := make(chan struct{})
			wrapped := &hookNextStore{
				memoryDeliveryStore: store,
				onFirstNext: func() {
					close(order1Entered)
					<-resume
				},
			}
			uc.SetDeliveryStore(wrapped)

			execDone := make(chan error, 1)
			var delivered int
			go func() {
				execDone <- mgr.Execute(svcOfflineCtx(t, 17), 17, new(pushRecorder), func(c life.Context) error {
					var derr error
					delivered, derr = uc.DeliverOfflineBatch(c.(core.Context), 8)
					return derr
				})
			}()

			<-order1Entered
			gateCtx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			session, err := mgr.Connect(gateCtx, 17, new(pushRecorder))
			require.NoError(t, err)
			close(resume)

			require.NoError(t, <-execDone)
			require.Equal(t, 1, delivered)
			acq, saves, rel := repo.lifecycleCounts()
			require.Equal(t, 1, acq)
			require.Equal(t, 1, saves)
			require.Equal(t, 0, rel)
			require.True(t, session.Valid())

			for range 4 {
				time.Sleep(time.Second)
				synctest.Wait()
			}
			for _, id := range []string{"tx-off-1", "tx-off-2", "tx-off-3"} {
				_, ok := store.isAcked(id)
				require.True(t, ok)
			}
			session.Close()
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})
}

type hookNextStore struct {
	*memoryDeliveryStore
	once        sync.Once
	onFirstNext func()
}

func (h *hookNextStore) NextPending(ctx context.Context, uid int64) (*settlement.Delivery, error) {
	if h.onFirstNext != nil {
		h.once.Do(h.onFirstNext)
	}
	return h.memoryDeliveryStore.NextPending(ctx, uid)
}
