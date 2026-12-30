package life

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestConnectGuardBlocksColdAndHotAttachWithoutInterruptingActiveSession(t *testing.T) {
	t.Parallel()

	node := new(retirementNode)
	var loads atomic.Int32
	m, stop := NewManager(slog.New(slog.NewTextHandler(io.Discard, nil)), node, NewContext, func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
		loads.Add(1)
		return &retirementPlayer{id: id}, false, nil
	})
	defer func() { require.NoError(t, stop()) }()

	var rejectPre atomic.Bool
	var rejectAttach atomic.Bool
	m.SetConnectGuard(
		func(ctx context.Context) error {
			if rejectPre.Load() {
				return ownership.ErrWrongServer
			}
			return nil
		},
		func(ctx context.Context, _ Persistent) error {
			if rejectAttach.Load() {
				return ownership.ErrWrongServer
			}
			return nil
		},
	)

	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17")

	// Cold pre-guard rejection performs zero loads.
	rejectPre.Store(true)
	_, err := m.Connect(ctx, 17, nil)
	require.ErrorIs(t, err, ownership.ErrWrongServer)
	require.Zero(t, loads.Load())

	// Valid connect activates worker and opens active session.
	rejectPre.Store(false)
	active, err := m.Connect(ctx, 17, nil)
	require.NoError(t, err)
	require.Equal(t, int32(1), loads.Load())
	require.True(t, active.Valid())

	// Hot attach rejection inside w.mu.Lock() must NOT close or replace the active session
	// and must NOT interrupt queued work on the worker.
	rejectAttach.Store(true)
	rejected, err := m.Connect(ctx, 17, nil)
	require.ErrorIs(t, err, ownership.ErrWrongServer)
	require.Nil(t, rejected)
	require.True(t, active.Valid())
	select {
	case <-active.Done():
		t.Fatal("active session was closed by rejected hot attach")
	default:
	}

	var ran atomic.Bool
	require.NoError(t, active.Call(func(Context, *ownership.Window) error {
		ran.Store(true)
		return nil
	}))
	require.True(t, ran.Load())
	require.Equal(t, int32(1), loads.Load())
}
