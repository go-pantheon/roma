package life

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
)

func blockColdAcquire(f *coldAdmission) func() {
	gate := make(chan struct{})
	acquire := f.m.newPersister
	f.m.newPersister = func(ctx context.Context, id int64, create bool) (Persistent, bool, error) {
		p, born, err := acquire(ctx, id, create)
		<-gate
		return p, born, err
	}
	f.offerSlot()
	return sync.OnceFunc(func() { close(gate) })
}

func TestWorkerFollowerLeavesBeforeLeader(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"cold_full", "in_acquire"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newColdAdmission(t, nil)
				release := f.offerSlot
				if phase == "in_acquire" {
					release = blockColdAcquire(f)
					defer release()
				}
				first, canceled := new(recordingResponder), new(recordingResponder)
				leader := f.connect(coldGate(t, "leader"), first)
				expectColdWait(t, leader)
				if phase == "in_acquire" {
					require.Equal(t, []coldLoad{{17, true, "leader"}}, f.loads)
				} else {
					require.Empty(t, f.loads)
				}

				ctx, cancel := context.WithTimeout(coldGate(t, "follower"), time.Millisecond)
				defer cancel()
				follower := f.connect(ctx, canceled)
				expectColdWait(t, follower)
				healthy := make(chan *Worker, 1)
				go func() {
					w, err := f.m.worker(t.Context(), 17, nil, false)
					if err != nil {
						t.Error(err)
					}
					healthy <- w
				}()
				svc, stop := context.WithCancel(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_SVC, 17, "svc"))
				defer stop()
				executed := make(chan error, 1)
				go func() {
					executed <- f.m.Execute(svc, 17, canceled, func(Context) error {
						t.Error("canceled follower ran a job")
						return nil
					})
				}()
				synctest.Wait()
				require.Empty(t, executed)
				stop()
				time.Sleep(time.Millisecond)
				expectColdFailure(t, follower, context.DeadlineExceeded)
				require.Len(t, executed, 1)
				require.ErrorIs(t, <-executed, context.Canceled)
				expectColdWait(t, leader)
				require.Nil(t, f.m.workers.Get(17))
				require.Len(t, f.m.cold, cap(f.m.cold))

				require.Empty(t, healthy)
				release()
				synctest.Wait()
				require.Len(t, healthy, 1)
				require.Same(t, f.m.workers.Get(17), <-healthy)
				f.checkSession(t, leader, "leader", first, canceled)
			})
		})
	}
}

func TestWorkerStopDuringAcquire(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	entered, gate := make(chan struct{}), make(chan struct{})
	player := &retirementPlayer{id: 17}
	m, cleanup := NewManager(slog.Default(), new(retirementNode), nil, NewContext,
		func(context.Context, int64, bool) (Persistent, bool, error) {
			close(entered)
			<-gate
			return player, false, nil
		})
	defer func() { require.NoError(t, cleanup()) }()
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	request := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := m.worker(ctx, 17, nil, false)
			done <- err
		}()
		return done
	}
	leader := request()
	<-entered
	stopped := make(chan error, 1)
	go func() { stopped <- m.Stop(ctx) }()
	// Wait for the snapshot writer to queue behind the admitted loader.
	require.Eventually(t, func() bool {
		if !m.admission.TryRLock() {
			return true
		}
		m.admission.RUnlock()
		return false
	}, time.Second, time.Millisecond)
	select {
	case err := <-request():
		require.ErrorIs(t, err, xerrors.ErrLifeStopped)
	case <-time.After(time.Second):
		t.Fatal("late request waited for the snapshot writer")
	}
	require.Empty(t, stopped)
	release()
	require.NoError(t, <-leader)
	require.NoError(t, <-stopped)
	require.Equal(t, 1, player.releases)
	require.Nil(t, m.workers.Get(17))
}

func TestWorkerAbortedLeaderWakesFollowers(t *testing.T) {
	t.Parallel()
	for _, exit := range []string{"panic", "goexit"} {
		t.Run(exit, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newColdAdmission(t, nil)
				acquire := f.m.newPersister
				f.m.newPersister = func(context.Context, int64, bool) (Persistent, bool, error) {
					if exit == "panic" {
						panic("aborted")
					}
					runtime.Goexit()
					return nil, false, nil
				}
				ended := make(chan any, 1)
				go func() {
					defer func() { ended <- recover() }()
					_, err := f.m.worker(t.Context(), 17, nil, false)
					t.Errorf("aborted leader returned: %v", err)
				}()
				synctest.Wait()
				follower := f.connect(coldGate(t, "waiting"), new(recordingResponder))
				expectColdWait(t, follower)
				f.offerSlot()
				require.Len(t, ended, 1)
				if exit == "panic" {
					require.Equal(t, "aborted", <-ended)
				} else {
					require.Nil(t, <-ended)
				}
				require.Len(t, follower, 1)
				got := <-follower
				require.Error(t, got.err)
				require.Nil(t, got.session)

				f.m.newPersister = acquire
				reply := new(recordingResponder)
				next := f.connect(coldGate(t, "next"), reply)
				f.checkSession(t, next, "next", reply, new(recordingResponder))
			})
		})
	}
}

func TestWorkerFollowerCancellationWinsReadyResult(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	close(done)
	for _, f := range []*workerFlight{
		{done: done, worker: new(Worker)},
		{done: done, skipped: true, err: context.DeadlineExceeded},
		{done: done, err: xerrors.ErrLifeStopped},
	} {
		w, retry, err := f.wait(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, retry)
		require.Nil(t, w)
	}
}
