package life

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

type retirementNode struct{ retired atomic.Bool }

func (n *retirementNode) Valid() bool                                 { return !n.retired.Load() }
func (n *retirementNode) Retire()                                     { n.retired.Store(true) }
func (*retirementNode) BootID() string                                { return "boot" }
func (n *retirementNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type retirementPlayer struct {
	id                  int64
	saveErr, releaseErr error
	saves, releases     int
}

func (p *retirementPlayer) ID() int64 { return p.id }
func (*retirementPlayer) Token() ownership.Token {
	return ownership.Token{Epoch: 1, BootID: "boot", ActivationID: "a"}
}
func (*retirementPlayer) Valid() bool                     { return true }
func (*retirementPlayer) UnsafeObject() any               { return nil }
func (p *retirementPlayer) Save(context.Context) error    { p.saves++; return p.saveErr }
func (p *retirementPlayer) Release(context.Context) error { p.releases++; return p.releaseErr }

func TestStopAfterLastWorkerRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		save, release, want error
	}{
		{"unknown save", fmt.Errorf("checkpoint: %w", ownership.ErrUnknown), nil, ownership.ErrUnknown},
		{"unknown release", nil, ownership.ErrUnknown, ownership.ErrUnknown},
		{"normal logout", nil, nil, nil},
		{"ownership lost", fmt.Errorf("save: %w", ownership.ErrFenced), nil, nil},
		{"already closed", nil, ownership.ErrClosed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := new(retirementNode)
			p := &retirementPlayer{id: 17, saveErr: tc.save, releaseErr: tc.release}
			m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) { return p, false, nil })
			defer func() { require.ErrorIs(t, cleanup(), tc.want) }()
			ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17")
			session, err := m.Connect(ctx, 17, nil)
			require.NoError(t, err)
			err = session.Call(func(c Context, _ *ownership.Window) error { c.ChangedImmediately(); return nil })
			require.ErrorIs(t, err, tc.save)
			if tc.save == nil {
				session.Close()
				require.ErrorIs(t, session.w.Stop(ctx), tc.release)
			}
			<-session.w.WaitStopped()
			require.Nil(t, m.workers.Get(17))
			require.Equal(t, tc.want == nil, node.Valid())
			require.Equal(t, 1, p.saves)
			if tc.save != nil {
				require.Zero(t, p.releases)
			} else {
				require.Equal(t, 1, p.releases)
			}
			require.ErrorIs(t, m.Stop(ctx), tc.want)
		})
	}
}

func TestStopWithResidentWorker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		release, want error
	}{
		{"unknown release", ownership.ErrUnknown, ownership.ErrUnknown},
		{"ownership lost", ownership.ErrFenced, nil},
		{"already closed", ownership.ErrClosed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := new(retirementNode)
			p := &retirementPlayer{id: 17, releaseErr: tc.release}
			m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) { return p, false, nil })
			w, err := m.worker(t.Context(), 17, nil, false)
			require.NoError(t, err)
			require.ErrorIs(t, cleanup(), tc.want)
			require.ErrorIs(t, w.Stop(t.Context()), tc.release)
			require.Equal(t, tc.want == nil, node.Valid())
			require.Equal(t, 1, p.releases)
		})
	}
}

func TestStopAfterUnknownActivation(t *testing.T) {
	t.Parallel()
	node := new(retirementNode)
	failure := fmt.Errorf("activation: %w", ownership.ErrUnknown)
	m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) { return nil, false, failure })
	_, err := m.worker(t.Context(), 17, nil, true)
	require.ErrorIs(t, err, failure)
	require.False(t, node.Valid())
	require.ErrorIs(t, cleanup(), failure)
}

func TestStopKeepsFirstRetirementFailure(t *testing.T) {
	t.Parallel()
	node := new(retirementNode)
	first, second := errors.New("first release"), errors.New("second release")
	m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
		failure := first
		if id == 2 {
			failure = second
		}
		return &retirementPlayer{id: id, releaseErr: failure}, false, nil
	})
	ctx := t.Context()
	one, err := m.worker(ctx, 1, nil, false)
	require.NoError(t, err)
	two, err := m.worker(ctx, 2, nil, false)
	require.NoError(t, err)
	require.ErrorIs(t, one.Stop(ctx), first)
	require.ErrorIs(t, two.Stop(ctx), second)
	err = cleanup()
	require.ErrorIs(t, err, first)
	require.NotErrorIs(t, err, second)
}
