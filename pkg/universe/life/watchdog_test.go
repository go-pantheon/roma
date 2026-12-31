package life

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestPerWorkerWatchdogPinsOldestStuckWorker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		node := new(retirementNode)
		players := map[int64]*retirementPlayer{
			1: {id: 1},
			2: {id: 2},
		}
		m, cleanup := NewManager(slog.Default(), node, NewContext, func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
			return players[id], false, nil
		})
		defer func() { _ = cleanup() }()

		var healthyTicks atomic.Int64
		m.RegisterSecondTick(func(c Context) error {
			if c.OID() == 2 {
				healthyTicks.Add(1)
			}
			return nil
		})

		ctx1 := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "1", xcontext.CtxOID, "1")
		ctx2 := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "2", xcontext.CtxOID, "2")
		s1, err := m.Connect(ctx1, 1, nil)
		require.NoError(t, err)
		s2, err := m.Connect(ctx2, 2, nil)
		require.NoError(t, err)

		entered := make(chan struct{})
		release := make(chan struct{})
		callDone := make(chan error, 1)
		stuckStart := time.Now()
		go func() {
			callDone <- s1.Call(func(Context, *ownership.Window) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		// Advance 13s while worker 2 keeps ticking every second.
		for range 13 {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		require.GreaterOrEqual(t, healthyTicks.Load(), int64(10))
		oldest := m.oldestProgressAt()
		require.False(t, oldest.IsZero())
		require.Equal(t, stuckStart, oldest)
		require.GreaterOrEqual(t, time.Since(oldest), 12*time.Second)

		close(release)
		require.NoError(t, <-callDone)
		synctest.Wait()

		// Once worker 1 finishes, healthy workers keep oldest fresh for 30s.
		for range 30 {
			time.Sleep(time.Second)
			synctest.Wait()
			require.Less(t, time.Since(m.oldestProgressAt()), 2*time.Second)
		}

		s1.Close()
		s2.Close()
		require.NoError(t, m.Stop(t.Context()))
	})
}

func TestPerWorkerWatchdogTracksStuckColdLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		node := new(retirementNode)
		entered := make(chan struct{})
		release := make(chan struct{})
		m, cleanup := NewManager(slog.Default(), node, NewContext, func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
			close(entered)
			<-release
			return &retirementPlayer{id: id}, false, nil
		})
		defer func() { _ = cleanup() }()

		ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "42", xcontext.CtxOID, "42")
		loadStart := time.Now()
		loadDone := make(chan error, 1)
		go func() {
			_, err := m.Connect(ctx, 42, nil)
			loadDone <- err
		}()
		<-entered

		for range 13 {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		oldest := m.oldestProgressAt()
		require.Equal(t, loadStart, oldest)
		require.GreaterOrEqual(t, time.Since(oldest), 12*time.Second)

		close(release)
		require.ErrorIs(t, <-loadDone, context.DeadlineExceeded)
		require.NoError(t, m.Stop(t.Context()))
	})
}
