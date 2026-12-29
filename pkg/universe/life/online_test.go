package life

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestOnlineSinceTracksContinuousBinding(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, stop := NewManager(slog.Default(), new(retirementNode), nil, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) {
			return &retirementPlayer{id: 17}, false, nil
		})
		defer func() { require.NoError(t, stop()) }()
		ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17")
		require.Zero(t, OnlineSince(ctx))
		bind := func(want time.Time) *Session {
			s, err := m.Connect(ctx, 17, nil)
			require.NoError(t, err)
			var since time.Time
			require.NoError(t, s.Call(func(c Context, _ *ownership.Window) error { since = OnlineSince(c); return nil }))
			require.Equal(t, want, since)
			return s
		}
		start := time.Now()
		first := bind(start)
		time.Sleep(2 * time.Second)
		second := bind(start)
		first.Close()
		second.Close()
		time.Sleep(4 * time.Second)
		third := bind(time.Now())
		third.Close()
	})
}
