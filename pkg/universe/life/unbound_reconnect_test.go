package life

import (
	"cmp"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func startUnboundDrain(t *testing.T, saveErr, releaseErr error) (*coldAdmission, <-chan error, func()) {
	t.Helper()
	f := newColdAdmission(t, nil)
	f.offerSlot()
	if errors.Is(saveErr, ownership.ErrUnknown) || errors.Is(releaseErr, ownership.ErrUnknown) {
		f.stopErr = ownership.ErrUnknown
	}
	old, resume := newIdlePlayer(t, retirementPlayer{id: 17, saveErr: saveErr, releaseErr: releaseErr})
	acquire := f.m.newPersister
	f.m.newPersister = func(context.Context, int64, bool) (Persistent, bool, error) {
		return old, false, nil
	}
	svc := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_SVC, 17, "svc")
	executed := make(chan error, 1)
	go func() {
		executed <- f.m.Execute(svc, 17, new(recordingResponder), func(c Context) error {
			c.Changed()
			return nil
		})
	}()
	synctest.Wait()
	f.m.newPersister = acquire
	require.Empty(t, executed)
	require.Equal(t, 1, old.saves)
	if saveErr == nil {
		require.Equal(t, 1, old.releases)
	} else {
		require.Zero(t, old.releases)
	}
	return f, executed, resume
}

func TestUnboundReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f, executed, resume := startUnboundDrain(t, nil, nil)
		old := f.m.workers.Get(17)
		require.NotNil(t, old)
		short, cancel := context.WithTimeout(coldGate(t, "short"), time.Millisecond)
		defer cancel()
		expired := new(recordingResponder)
		first := f.connect(short, expired)
		expectIdleWait(t, first)
		time.Sleep(time.Millisecond)
		expectColdFailure(t, first, context.DeadlineExceeded)

		reply := new(recordingResponder)
		next := f.connect(coldGate(t, "next"), reply)
		expectIdleWait(t, next)
		require.ErrorIs(t, f.m.Execute(t.Context(), 17, nil, func(Context) error {
			t.Error("job ran during unbound drain")
			return nil
		}), xerrors.ErrLifeStopped)
		require.Empty(t, f.loads)
		require.Empty(t, executed)
		resume()
		synctest.Wait()
		require.NoError(t, <-executed)
		require.NotSame(t, old, f.m.workers.Get(17))
		f.checkSession(t, next, "next", reply, expired)
	})
}

func TestUnboundReconnectFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		save, release, want error
	}{
		{"shutdown", nil, nil, xerrors.ErrLifeStopped},
		{"node fenced", nil, nil, ownership.ErrFenced},
		{"save unknown", ownership.ErrUnknown, nil, ownership.ErrUnknown},
		{"release unknown", nil, ownership.ErrUnknown, ownership.ErrUnknown},
		{"save fenced", ownership.ErrFenced, nil, ownership.ErrFenced},
		{"release fenced", nil, ownership.ErrFenced, ownership.ErrFenced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f, executed, resume := startUnboundDrain(t, tc.save, tc.release)
				next := f.connect(coldGate(t, "next"), new(recordingResponder))
				expectIdleWait(t, next)
				if tc.name == "shutdown" {
					f.m.shutdown()
					synctest.Wait()
					require.Empty(t, executed)
				} else {
					if tc.name == "node fenced" {
						f.node.Retire()
					}
					resume()
				}
				expectColdFailure(t, next, tc.want)
				resume()
				require.ErrorIs(t, <-executed, cmp.Or(tc.save, tc.release))
				require.Empty(t, f.loads)
				require.Nil(t, f.m.workers.Get(17))
			})
		})
	}
}

func TestUnboundExecutePreservesExplicitStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newColdAdmission(t, nil)
		f.offerSlot()
		old, resume := newIdlePlayer(t, retirementPlayer{id: 17, saveErr: ownership.ErrFenced})
		f.m.newPersister = func(context.Context, int64, bool) (Persistent, bool, error) {
			return old, false, nil
		}
		finish := make(chan struct{})
		executed := make(chan error, 1)
		go func() {
			executed <- f.m.Execute(t.Context(), 17, new(recordingResponder), func(c Context) error {
				<-finish
				c.Changed()
				return nil
			})
		}()
		synctest.Wait()
		w := f.m.workers.Get(17)
		require.NotNil(t, w)
		stopped := make(chan error, 1)
		go func() { stopped <- w.Stop(t.Context()) }()
		synctest.Wait()
		close(finish)
		synctest.Wait()
		require.Equal(t, 1, old.saves)
		require.Empty(t, executed)
		expectColdFailure(t, f.connect(coldGate(t, "next"), new(recordingResponder)), xerrors.ErrLifeStopped)
		resume()
		require.ErrorIs(t, <-executed, ownership.ErrFenced)
		require.ErrorIs(t, <-stopped, ownership.ErrFenced)
	})
}
