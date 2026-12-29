package life

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"

	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
)

func TestExecuteCancellationAtAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := &mixedColdPlayer{retirementPlayer: retirementPlayer{id: 17}}
		m, cleanup := NewManager(slog.Default(), new(retirementNode), nil, NewContext,
			func(context.Context, int64, bool) (Persistent, bool, error) {
				return p, false, nil
			})
		defer func() { require.NoError(t, cleanup()) }()
		svc := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_SVC, 17, "svc")
		w, err := m.worker(svc, 17, nil, false)
		require.NoError(t, err)
		// Cancel inside Valid, with the admission mutex already held.
		before, cancel := context.WithCancel(svc)
		defer cancel()
		p.cancelOnValid = cancel
		err = m.Execute(before, 17, nil, func(c Context) error {
			t.Error("canceled job ran")
			c.ChangedImmediately()
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		require.Same(t, w, m.workers.Get(17))
		require.Zero(t, p.saves)
		require.Zero(t, p.releases)

		// A callback that has already started must finish, even on cancellation.
		p.cancelOnValid = nil
		after, stop := context.WithCancel(svc)
		defer stop()
		err = m.Execute(after, 17, nil, func(c Context) error {
			stop()
			c.ChangedImmediately()
			return c.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		require.Nil(t, m.workers.Get(17))
		require.Equal(t, 1, p.saves)
		require.Equal(t, 1, p.releases)
	})
}
