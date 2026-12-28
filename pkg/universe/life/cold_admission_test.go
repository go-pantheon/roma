package life

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

type coldLoad struct {
	id      int64
	create  bool
	referer string
}

type coldAdmission struct {
	m       *Manager
	node    retirementNode
	player  retirementPlayer
	loads   []coldLoad
	held    int
	stopErr error
}

// Occupy the real cold semaphore without creating any unrelated workers.
func newColdAdmission(t *testing.T, loadFailure error) *coldAdmission {
	t.Helper()
	f := &coldAdmission{player: retirementPlayer{id: 17}}
	m, stop := NewManager(slog.Default(), &f.node, nil, NewContext, func(ctx context.Context, id int64, create bool) (Persistent, bool, error) {
		f.loads = append(f.loads, coldLoad{id, create, xcontext.GateReferer(ctx)})
		if loadFailure != nil {
			<-ctx.Done()
			return nil, false, loadFailure
		}
		return &f.player, false, nil
	})
	m.RegisterOnLoadEvent(func(c Context) error { return c.Push(1, 10, 17, nil) })
	f.m = m
	f.held = cap(m.cold)
	for range f.held {
		m.cold <- struct{}{}
	}
	t.Cleanup(func() {
		err := stop()
		require.ErrorIs(t, err, f.stopErr)
		require.Len(t, m.cold, f.held)
		for range f.held {
			<-m.cold
		}
		require.Empty(t, m.cold)
		require.Zero(t, m.workers.SimilarCount())
	})
	return f
}

func (f *coldAdmission) offerSlot() {
	<-f.m.cold
	f.held--
	synctest.Wait()
}

type coldConnectResult struct {
	session *Session
	err     error
}

func (f *coldAdmission) connect(ctx context.Context, reply Responsive) <-chan coldConnectResult {
	ch := make(chan coldConnectResult, 1)
	go func() {
		s, err := f.m.Connect(ctx, 17, reply)
		ch <- coldConnectResult{s, err}
	}()
	synctest.Wait()
	return ch
}

func expectColdWait(t *testing.T, result <-chan coldConnectResult) {
	t.Helper()
	select {
	case early := <-result:
		t.Fatalf("Connect returned before a cold slot was available: session=%t, err=%v", early.session != nil, early.err)
	default:
	}
}

func coldGate(t *testing.T, gate string) context.Context {
	t.Helper()
	return sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, 17, gate)
}

func expectColdFailure(t *testing.T, result <-chan coldConnectResult, cause error) {
	t.Helper()
	synctest.Wait()
	require.Len(t, result, 1)
	got := <-result
	require.ErrorIs(t, got.err, cause)
	require.Nil(t, got.session)
}

func (f *coldAdmission) checkSession(t *testing.T, result <-chan coldConnectResult, gate string, active, canceled *recordingResponder) {
	t.Helper()
	require.Len(t, result, 1)
	got := <-result
	require.NoError(t, got.err)
	s := got.session
	require.NotNil(t, s)
	defer s.Close()
	require.True(t, s.Valid())
	require.Equal(t, gate, s.w.Referer())
	require.Equal(t, f.player.Token(), s.Token())
	require.Equal(t, []coldLoad{{17, true, gate}}, f.loads)
	require.NoError(t, s.Call(func(c Context, _ *ownership.Window) error { return c.Push(1, 20, 17, nil) }))
	pushes, _ := active.snapshot()
	require.Equal(t, []int32{10, 20}, pushes)
	pushes, _ = canceled.snapshot()
	require.Empty(t, pushes)
	require.True(t, f.node.Valid())
	require.Zero(t, f.player.releases)
	require.NoError(t, f.m.Stop(t.Context()))
	require.Equal(t, 1, f.player.releases)
}

func TestColdAdmissionConnect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		timeout        bool
		cancelFollower bool
	}{
		{name: "cancel_leader"},
		{name: "leader_deadline", timeout: true},
		{name: "cancel_follower", cancelFollower: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newColdAdmission(t, nil)
				first, second := new(recordingResponder), new(recordingResponder)
				ctx, cancel := context.WithTimeout(coldGate(t, "first"), 100*time.Millisecond)
				defer cancel()
				next, cancelNext := context.WithCancel(coldGate(t, "second"))
				defer cancelNext()
				leader := f.connect(ctx, first)
				follower := f.connect(next, second)
				expectColdWait(t, leader)
				expectColdWait(t, follower)
				require.Empty(t, f.loads)

				if tc.cancelFollower {
					cancelNext()
					synctest.Wait()
					f.offerSlot()
					expectColdFailure(t, follower, context.Canceled)
					f.checkSession(t, leader, "first", first, second)
					return
				}
				if tc.timeout {
					time.Sleep(100 * time.Millisecond)
					expectColdFailure(t, leader, context.DeadlineExceeded)
				} else {
					cancel()
					expectColdFailure(t, leader, context.Canceled)
				}
				expectColdWait(t, follower)
				require.Empty(t, f.loads)
				f.offerSlot()
				f.checkSession(t, follower, "second", second, first)
			})
		})
	}
}

func TestColdAdmissionNoWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newColdAdmission(t, nil)
		ctx, cancel := context.WithCancel(coldGate(t, "alone"))
		defer cancel()
		leader := f.connect(ctx, new(recordingResponder))
		expectColdWait(t, leader)
		cancel()
		expectColdFailure(t, leader, context.Canceled)
		f.offerSlot()
		require.Empty(t, f.loads)
		require.Nil(t, f.m.workers.Get(17))
		require.True(t, f.node.Valid())
	})
}

func TestColdAdmissionAlreadyCanceled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newColdAdmission(t, nil)
		first, cancelFirst := context.WithCancel(coldGate(t, "first"))
		defer cancelFirst()
		leader := f.connect(first, new(recordingResponder))
		expectColdWait(t, leader)
		ctx, cancel := context.WithCancel(coldGate(t, "canceled"))
		cancel()
		// An already canceled caller must not join the blocked flight.
		expectColdFailure(t, f.connect(ctx, new(recordingResponder)), context.Canceled)
		cancelFirst()
		expectColdFailure(t, leader, context.Canceled)
		f.offerSlot()
		expectColdFailure(t, f.connect(ctx, new(recordingResponder)), context.Canceled)
		require.Empty(t, f.loads)
	})
}

func TestColdAdmissionRechecksNodeAndStop(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"fenced", "stop"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newColdAdmission(t, nil)
				ctx, cancel := context.WithCancel(coldGate(t, "first"))
				defer cancel()
				leader := f.connect(ctx, new(recordingResponder))
				follower := f.connect(coldGate(t, "second"), new(recordingResponder))
				expectColdWait(t, leader)
				expectColdWait(t, follower)
				if name == "fenced" {
					f.node.Retire()
				}
				cancel()
				expectColdFailure(t, leader, context.Canceled)
				if name == "fenced" {
					expectColdFailure(t, follower, ownership.ErrFenced)
				} else {
					expectColdWait(t, follower)
					require.NoError(t, f.m.Stop(t.Context()))
					expectColdFailure(t, follower, xerrors.ErrLifeStopped)
					require.True(t, f.node.Valid())
				}
				f.offerSlot()
				require.Empty(t, f.loads)
			})
		})
	}
}

func TestColdAdmissionNoRetryAfterLoad(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{
		"canceled": context.Canceled,
		"unknown":  ownership.ErrUnknown,
		"fenced":   ownership.ErrFenced,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newColdAdmission(t, cause)
				if errors.Is(cause, ownership.ErrUnknown) {
					f.stopErr = cause
				}
				f.offerSlot()
				ctx, cancel := context.WithCancel(coldGate(t, "first"))
				defer cancel()
				leader := f.connect(ctx, new(recordingResponder))
				want := []coldLoad{{17, true, "first"}}
				require.Equal(t, want, f.loads)
				require.Len(t, f.m.cold, cap(f.m.cold))
				follower := f.connect(coldGate(t, "second"), new(recordingResponder))
				require.Empty(t, leader)
				require.Empty(t, follower)
				cancel()
				expectColdFailure(t, leader, cause)
				expectColdFailure(t, follower, cause)
				require.Equal(t, want, f.loads)
				require.Nil(t, f.m.workers.Get(17))
				require.Equal(t, !errors.Is(cause, ownership.ErrUnknown), f.node.Valid())
			})
		})
	}
}
