package life

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/stretchr/testify/require"
)

type idlePlayer struct {
	retirementPlayer
	resume chan struct{}
}

func (p *idlePlayer) Valid() bool { return p.releases == 0 }

func (p *idlePlayer) Save(ctx context.Context) error {
	err := p.retirementPlayer.Save(ctx)
	if err != nil {
		<-p.resume
	}
	return err
}

func (p *idlePlayer) Release(ctx context.Context) error {
	// Ownership can disappear before the storage acknowledgement arrives.
	err := p.retirementPlayer.Release(ctx)
	<-p.resume
	return err
}

func newIdlePlayer(t *testing.T, player retirementPlayer) (*idlePlayer, func()) {
	t.Helper()
	p := &idlePlayer{player, make(chan struct{})}
	resume := sync.OnceFunc(func() { close(p.resume) })
	t.Cleanup(resume)
	return p, resume
}

func startIdleDrain(t *testing.T, saveErr, releaseErr error) (*coldAdmission, *Session, func()) {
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
	s, err := f.m.Connect(coldGate(t, "old"), 17, new(recordingResponder))
	require.NoError(t, err)
	f.m.newPersister = acquire // The fixture records only subsequent loads.
	s.Close()
	// Dirty the worker after the last periodic checkpoint, just before the idle tick.
	time.Sleep(constants.WorkerReconnectGrace - constants.WorkerSecondTickDuration)
	require.NoError(t, f.m.Execute(t.Context(), 17, nil, func(c Context) error {
		c.Changed()
		return nil
	}))
	time.Sleep(constants.WorkerSecondTickDuration)
	synctest.Wait()
	require.Equal(t, 1, old.saves)
	if saveErr == nil {
		require.Equal(t, 1, old.releases)
	} else {
		require.Zero(t, old.releases)
	}
	require.Same(t, s.w, f.m.workers.Get(17))
	return f, s, resume
}

func expectIdleWait(t *testing.T, result <-chan coldConnectResult) {
	t.Helper()
	select {
	case got := <-result:
		t.Fatalf("Connect returned during idle drain: session=%t, err=%v", got.session != nil, got.err)
	default:
	}
}

func TestIdleReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f, old, resume := startIdleDrain(t, nil, nil)
		short, cancel := context.WithTimeout(coldGate(t, "short"), time.Millisecond)
		defer cancel()
		expired := new(recordingResponder)
		first := f.connect(short, expired)
		time.Sleep(time.Millisecond)
		expectColdFailure(t, first, context.DeadlineExceeded)

		reply := new(recordingResponder)
		next := f.connect(coldGate(t, "next"), reply)
		expectIdleWait(t, next)
		require.Empty(t, f.loads)
		replay := func(Context) error {
			t.Error("job replayed during retirement")
			return nil
		}
		require.ErrorIs(t, f.m.Execute(t.Context(), 17, nil, replay), xerrors.ErrLifeStopped)
		require.ErrorIs(t, old.Call(func(c Context, _ *ownership.Window) error { return replay(c) }), xerrors.ErrLifeStopped)
		resume()
		synctest.Wait()
		require.NotSame(t, old.w, f.m.workers.Get(17))
		require.False(t, old.Valid())
		f.checkSession(t, next, "next", reply, expired)
	})
}

func TestIdleReconnectFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		save, release, want error
	}{
		{"cancel", nil, nil, context.Canceled},
		{"shutdown", nil, nil, xerrors.ErrLifeStopped},
		{"fenced", nil, nil, ownership.ErrFenced},
		{"save", ownership.ErrUnknown, nil, ownership.ErrUnknown},
		{"release", nil, ownership.ErrUnknown, ownership.ErrUnknown},
		{"closed", nil, ownership.ErrClosed, ownership.ErrClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f, _, resume := startIdleDrain(t, tc.save, tc.release)
				ctx, cancel := context.WithCancel(coldGate(t, "next"))
				defer cancel()
				next := f.connect(ctx, new(recordingResponder))
				expectIdleWait(t, next)
				switch tc.name {
				case "cancel":
					cancel()
				case "shutdown":
					f.m.shutdown() // Must wake Connect before Release returns.
				case "fenced":
					f.node.Retire()
					resume()
				default:
					resume()
				}
				expectColdFailure(t, next, tc.want)
				resume()
				synctest.Wait()
				require.Empty(t, f.loads)
				require.Nil(t, f.m.workers.Get(17))
			})
		})
	}
}

func TestIdleReconnectDuringLookup(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"shutdown", "fenced"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f, _, resume := startIdleDrain(t, nil, nil)
				finish := blockColdAcquire(f)
				defer finish()
				next := f.connect(coldGate(t, "next"), new(recordingResponder))
				resume()
				synctest.Wait()
				require.Len(t, f.loads, 1)
				if name == "shutdown" {
					f.m.shutdown()
					// Shutdown needs the loader's admission lock. Observe Connect before unblocking storage.
					got := <-next
					require.ErrorIs(t, got.err, xerrors.ErrLifeStopped)
					require.Nil(t, got.session)
					finish()
				} else {
					f.node.Retire()
					finish()
					expectColdFailure(t, next, ownership.ErrFenced)
				}
			})
		})
	}
}

func TestIdleReconnectLookupDeadline(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"original", "no_deadline"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f, _, resume := startIdleDrain(t, nil, nil)
				f.offerSlot() // Keep a spare slot so a duplicate load would be observable.
				second, finish := newIdlePlayer(t, retirementPlayer{id: 17})
				acquire := f.m.newPersister
				f.m.newPersister = func(ctx context.Context, id int64, create bool) (Persistent, bool, error) {
					p, born, err := acquire(ctx, id, create)
					if len(f.loads) == 1 {
						// The store confirms acquisition only after the caller's budget expires.
						<-ctx.Done()
						p = second
					}
					return p, born, err
				}
				ctx := coldGate(t, "next")
				budget := constants.WorkerPersistTimeout
				if name == "original" {
					budget = 2 * time.Second
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, budget)
					defer cancel()
				}
				next := f.connect(ctx, new(recordingResponder))
				time.Sleep(time.Second)
				resume()
				synctest.Wait()
				require.Equal(t, []coldLoad{{17, true, "next"}}, f.loads)
				time.Sleep(budget - time.Second - time.Millisecond)
				synctest.Wait()
				require.Empty(t, next)
				time.Sleep(time.Millisecond)
				expectColdFailure(t, next, context.DeadlineExceeded)
				require.Equal(t, 1, second.releases)
				follower := f.connect(coldGate(t, "follower"), new(recordingResponder))
				require.Empty(t, follower)
				require.Len(t, f.loads, 1)
				finish()
				expectColdFailure(t, follower, context.DeadlineExceeded)
				require.Nil(t, f.m.workers.Get(17))
				require.Len(t, f.loads, 1)
			})
		})
	}
}
