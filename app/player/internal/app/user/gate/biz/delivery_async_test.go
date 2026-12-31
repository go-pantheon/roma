package biz

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type asyncSlowDeliveryStore struct {
	*memoryDeliveryStore
	nextDelay   atomic.Int64
	getDelay    atomic.Int64
	nextEntered chan struct{}
	getEntered  chan struct{}
	nextActive  atomic.Int32
	maxActive   atomic.Int32
}

func (s *asyncSlowDeliveryStore) NextPending(ctx context.Context, uid int64) (*settlement.Delivery, error) {
	cur := s.nextActive.Add(1)
	defer s.nextActive.Add(-1)
	for {
		prev := s.maxActive.Load()
		if cur <= prev || s.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	if d := time.Duration(s.nextDelay.Load()); d > 0 {
		select {
		case s.nextEntered <- struct{}{}:
		default:
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.memoryDeliveryStore.NextPending(ctx, uid)
}

func (s *asyncSlowDeliveryStore) Get(ctx context.Context, order settlement.Delivery) (*settlement.DeliveryProof, error) {
	if d := time.Duration(s.getDelay.Load()); d > 0 {
		select {
		case s.getEntered <- struct{}{}:
		default:
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.memoryDeliveryStore.Get(ctx, order)
}

func TestAsyncDeliveryUnblocksOrdinaryRequestAndPreservesCAS(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	t.Run("NextPending_1900ms_does_not_block_ordinary_request_and_completes_CAS", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
			require.NoError(t, err)

			o1 := testDeliveryOrder(scope, "tx-a1b-1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
			base := newMemoryDeliveryStore(scope, o1)
			store := &asyncSlowDeliveryStore{
				memoryDeliveryStore: base,
				nextEntered:         make(chan struct{}, 4),
				getEntered:          make(chan struct{}, 4),
			}
			store.nextDelay.Store(int64(1900 * time.Millisecond))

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

			<-store.nextEntered

			start := time.Now()
			var sc *climsg.SCUpdateName
			err = session.Call(func(c life.Context, _ *ownership.Window) error {
				sc, err = uc.UpdateName(c.(core.Context), &climsg.CSUpdateName{Name: "Fast"})
				return err
			})
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Equal(t, climsg.SCUpdateName_Succeeded, sc.Code)
			require.Zero(t, elapsed)

			time.Sleep(1 * time.Second)
			synctest.Wait()
			require.Equal(t, int32(1), store.maxActive.Load())

			store.nextDelay.Store(0)
			time.Sleep(1 * time.Second)
			synctest.Wait()
			require.Equal(t, 1, repo.saveCount())

			time.Sleep(1 * time.Second)
			synctest.Wait()
			proof, acked := store.isAcked("tx-a1b-1")
			require.True(t, acked)
			require.Equal(t, int64(2), proof.Version)

			var bal uint64
			require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
				bal = c.(core.Context).User().Storage().Items[1].Amount()
				return nil
			}))
			require.Equal(t, uint64(1000), bal)

			session.Close()
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})

	t.Run("Get_2s_does_not_block_ordinary_request_and_stop_cancels_inflight", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
			require.NoError(t, err)

			o1 := testDeliveryOrder(scope, "tx-a1b-g1", 17, 1, 1, 99, map[int64]uint64{1: 1000})
			proof1 := settlement.DeliveryProof{Order: o1, Version: 1, Epoch: 1, BootID: "boot-1", ActivationID: "act-1"}
			base := newMemoryDeliveryStore(scope, o1)
			require.NoError(t, base.Ack(t.Context(), proof1))

			store := &asyncSlowDeliveryStore{
				memoryDeliveryStore: base,
				nextEntered:         make(chan struct{}, 4),
				getEntered:          make(chan struct{}, 4),
			}
			store.getDelay.Store(int64(2 * time.Second))

			node := new(loginNode)
			repo := newMemoryUserRepo(t, 17, func(u *userobj.User) {
				u.DeliveryReceipt = cloneDeliveryProofPtr(&proof1)
			})
			users := domain.NewUserDomain(repo)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()

			uc := ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)
			ctx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			session, err := mgr.Connect(ctx, 17, new(pushRecorder))
			require.NoError(t, err)

			<-store.getEntered

			start := time.Now()
			err = session.Call(func(c life.Context, _ *ownership.Window) error {
				_, err := uc.UpdateName(c.(core.Context), &climsg.CSUpdateName{Name: "FastGet"})
				return err
			})
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Zero(t, elapsed)

			session.Close()
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})

	t.Run("fenced_during_inflight_NextPending_causes_zero_mutation_and_zero_save", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
			require.NoError(t, err)

			o1 := testDeliveryOrder(scope, "tx-a1b-fence", 17, 1, 1, 99, map[int64]uint64{1: 1000})
			base := newMemoryDeliveryStore(scope, o1)
			store := &asyncSlowDeliveryStore{
				memoryDeliveryStore: base,
				nextEntered:         make(chan struct{}, 4),
				getEntered:          make(chan struct{}, 4),
			}
			store.nextDelay.Store(int64(1500 * time.Millisecond))

			node := new(loginNode)
			repo := newMemoryUserRepo(t, 17, nil)
			users := domain.NewUserDomain(repo)
			mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
			defer stop()

			_ = ProvideUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default(), store)
			ctx := xcontext.AppendToServerContext(t.Context(),
				xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, "192.0.2.1")
			_, err = mgr.Connect(ctx, 17, new(pushRecorder))
			require.NoError(t, err)

			<-store.nextEntered
			repo.switchOwner(2, "boot-2", "act-2")

			time.Sleep(2 * time.Second)
			synctest.Wait()

			require.Zero(t, repo.saveCount())
			_, acked := store.isAcked("tx-a1b-fence")
			require.False(t, acked)
			require.NoError(t, mgr.Stop(t.Context()))
		})
	})
}
