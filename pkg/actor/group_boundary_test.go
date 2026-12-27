package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func expectPending(t *testing.T, ch <-chan error, label string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-ch:
		t.Fatalf("%s completed early: %v", label, err)
	default:
	}
}

func expectOpen(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-ch:
		t.Fatalf("%s closed early", label)
	default:
	}
}

func expectClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-ch:
	default:
		t.Fatalf("%s did not close", label)
	}
}

func expectRecvErr(t *testing.T, ch <-chan error, want error, label string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-ch:
		if want == nil {
			if err != nil {
				t.Fatalf("%s error = %v, want nil", label, err)
			}
			return
		}
		if !errors.Is(err, want) {
			t.Fatalf("%s error = %v, want %v", label, err, want)
		}
	default:
		t.Fatalf("%s did not complete", label)
	}
}

func expectDoErr[K comparable](t *testing.T, g *Group[K], ctx context.Context, key K, want error, calls *atomic.Int32, label string) {
	t.Helper()
	err := g.Do(ctx, key, func() error {
		calls.Add(1)
		return nil
	})
	if want == nil {
		if err != nil {
			t.Fatalf("%s error = %v, want nil", label, err)
		}
		return
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s error = %v, want %v", label, err, want)
	}
}

func activeKeyCount[K comparable](g *Group[K]) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active)
}

func TestGroupAdmissionWaitCancelAndDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := New[int](2, 3)
		sentinelRunner := errors.New("runner result")
		sentinelWaiter := errors.New("waiter result")

		runnerEntered := make(chan struct{})
		releaseRunner := make(chan struct{})
		unblockRunner := sync.OnceFunc(func() { close(releaseRunner) })
		defer unblockRunner()
		runnerDone := make(chan error, 1)
		var runnerBufReleased, runnerSawReleased atomic.Bool
		var runnerCalls atomic.Int32

		runnerCtx, cancelRunner := context.WithCancel(t.Context())
		defer cancelRunner()
		go func() {
			err := g.Do(runnerCtx, 1, func() error {
				close(runnerEntered)
				<-releaseRunner
				runnerSawReleased.Store(runnerBufReleased.Load())
				runnerCalls.Add(1)
				return sentinelRunner
			})
			runnerBufReleased.Store(true)
			runnerDone <- err
		}()
		expectClosed(t, runnerEntered, "runner entered")

		var waitACalls, waitBCalls, waitCCalls atomic.Int32
		waitACtx, cancelWaitA := context.WithCancel(t.Context())
		defer cancelWaitA()
		waitADone := make(chan error, 1)
		go func() {
			waitADone <- g.Do(waitACtx, 1, func() error {
				waitACalls.Add(1)
				return nil
			})
		}()

		waitBEntered := make(chan struct{})
		releaseWaitB := make(chan struct{})
		unblockWaitB := sync.OnceFunc(func() { close(releaseWaitB) })
		defer unblockWaitB()
		waitBDone := make(chan error, 1)
		go func() {
			waitBDone <- g.Do(t.Context(), 1, func() error {
				close(waitBEntered)
				<-releaseWaitB
				waitBCalls.Add(1)
				return sentinelWaiter
			})
		}()
		expectPending(t, waitADone, "waiter A queued")
		expectPending(t, waitBDone, "waiter B queued")

		// Key 1 is full (1 runner + 2 waiters): additional live call returns ErrBusy,
		// pre-canceled call returns context.Canceled, and other keys still make progress.
		var busyCalls, otherKeyCalls atomic.Int32
		expectDoErr(t, g, t.Context(), 1, ErrBusy, &busyCalls, "saturated key 1")
		preCanceled, cancelPre := context.WithCancel(t.Context())
		cancelPre()
		expectDoErr(t, g, preCanceled, 1, context.Canceled, &busyCalls, "pre-canceled on full key")
		expectDoErr(t, g, t.Context(), 2, nil, &otherKeyCalls, "other key 2")
		expectDoErr(t, g, t.Context(), 3, nil, &otherKeyCalls, "other key 3 after key 2 cleanup")
		if busyCalls.Load() != 0 || otherKeyCalls.Load() != 2 || activeKeyCount(g) != 1 {
			t.Fatalf("counts busy=%d other=%d active=%d", busyCalls.Load(), otherKeyCalls.Load(), activeKeyCount(g))
		}

		// Canceling queued waiter A skips its callback and frees its queue slot.
		cancelWaitA()
		expectRecvErr(t, waitADone, context.Canceled, "waiter A")
		if waitACalls.Load() != 0 {
			t.Fatalf("canceled waiter A invoked %d times", waitACalls.Load())
		}

		waitCCtx, cancelWaitC := context.WithCancel(t.Context())
		defer cancelWaitC()
		waitCDone := make(chan error, 1)
		go func() {
			waitCDone <- g.Do(waitCCtx, 1, func() error {
				waitCCalls.Add(1)
				return nil
			})
		}()
		expectPending(t, waitCDone, "replacement waiter C queued")
		expectDoErr(t, g, t.Context(), 1, ErrBusy, &busyCalls, "re-saturated key 1")
		cancelWaitC()
		expectRecvErr(t, waitCDone, context.Canceled, "waiter C")
		if waitCCalls.Load() != 0 {
			t.Fatalf("canceled waiter C invoked %d times", waitCCalls.Load())
		}

		// Canceling the already-running callback does not return early, release its
		// borrowed buffer, or hand key 1 to waiter B.
		cancelRunner()
		expectPending(t, runnerDone, "in-flight runner after cancel")
		expectOpen(t, waitBEntered, "waiter B while runner still active")
		if runnerBufReleased.Load() {
			t.Fatal("runner borrowed buffer released before Do returned")
		}

		// Stop rejects new live-context calls and waits for both the in-flight runner
		// and the uncanceled queued waiter B.
		stopDone := make(chan struct{})
		go func() {
			g.Stop()
			close(stopDone)
		}()
		expectOpen(t, stopDone, "Stop while runner and waiter B admitted")

		var stoppedCalls atomic.Int32
		expectDoErr(t, g, t.Context(), 1, ErrStopped, &stoppedCalls, "post-Stop key 1")
		expectDoErr(t, g, t.Context(), 2, ErrStopped, &stoppedCalls, "post-Stop key 2")
		if stoppedCalls.Load() != 0 {
			t.Fatalf("post-Stop callbacks invoked %d times", stoppedCalls.Load())
		}

		unblockRunner()
		expectRecvErr(t, runnerDone, sentinelRunner, "runner")
		if runnerCalls.Load() != 1 || runnerSawReleased.Load() || !runnerBufReleased.Load() {
			t.Fatalf("runner state calls=%d sawReleased=%v released=%v",
				runnerCalls.Load(), runnerSawReleased.Load(), runnerBufReleased.Load())
		}

		expectClosed(t, waitBEntered, "waiter B entered after runner finished")
		expectOpen(t, stopDone, "Stop while waiter B executing")

		unblockWaitB()
		expectRecvErr(t, waitBDone, sentinelWaiter, "waiter B")
		expectClosed(t, stopDone, "Stop after all admitted work drained")

		if waitBCalls.Load() != 1 || busyCalls.Load() != 0 || activeKeyCount(g) != 0 {
			t.Fatalf("final state waitB=%d busy=%d active=%d", waitBCalls.Load(), busyCalls.Load(), activeKeyCount(g))
		}
	})
}

func TestGroupWaitingTimeoutVsInFlightTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := New[int](1, 2)

		runnerEntered := make(chan struct{})
		releaseRunner := make(chan struct{})
		unblockRunner := sync.OnceFunc(func() { close(releaseRunner) })
		defer unblockRunner()
		runnerDone := make(chan error, 1)
		var runnerBufReleased, runnerSawReleased atomic.Bool
		var runnerCalls, timedOutWaiterCalls, replacementCalls atomic.Int32

		runnerCtx, cancelRunner := context.WithTimeout(t.Context(), time.Second)
		defer cancelRunner()
		go func() {
			err := g.Do(runnerCtx, 1, func() error {
				close(runnerEntered)
				<-releaseRunner
				runnerSawReleased.Store(runnerBufReleased.Load())
				runnerCalls.Add(1)
				return nil
			})
			runnerBufReleased.Store(true)
			runnerDone <- err
		}()
		expectClosed(t, runnerEntered, "runner entered")

		waitCtx, cancelWait := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancelWait()
		waitDone := make(chan error, 1)
		go func() {
			waitDone <- g.Do(waitCtx, 1, func() error {
				timedOutWaiterCalls.Add(1)
				return nil
			})
		}()
		expectPending(t, waitDone, "timed waiter queued")

		// Advance virtual clock to expire only the queued waiter.
		time.Sleep(500 * time.Millisecond)
		expectRecvErr(t, waitDone, context.DeadlineExceeded, "queued waiter timeout")
		if timedOutWaiterCalls.Load() != 0 {
			t.Fatalf("timed-out waiter invoked %d times", timedOutWaiterCalls.Load())
		}

		// Freed slot admits a replacement waiter immediately.
		nextEntered := make(chan struct{})
		nextDone := make(chan error, 1)
		go func() {
			nextDone <- g.Do(t.Context(), 1, func() error {
				close(nextEntered)
				replacementCalls.Add(1)
				return nil
			})
		}()
		expectPending(t, nextDone, "replacement waiter queued")

		// Advance virtual clock past the in-flight runner's deadline.
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if !errors.Is(runnerCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("runnerCtx.Err() = %v, want DeadlineExceeded", runnerCtx.Err())
		}
		expectPending(t, runnerDone, "in-flight runner after deadline")
		expectOpen(t, nextEntered, "replacement waiter while runner active")
		if runnerBufReleased.Load() {
			t.Fatal("in-flight runner buffer released on deadline before Do returned")
		}

		unblockRunner()
		expectRecvErr(t, runnerDone, nil, "runner completion")
		expectRecvErr(t, nextDone, nil, "replacement waiter completion")
		g.Stop()

		if runnerCalls.Load() != 1 || replacementCalls.Load() != 1 || runnerSawReleased.Load() || !runnerBufReleased.Load() || activeKeyCount(g) != 0 {
			t.Fatalf("final state runner=%d next=%d sawReleased=%v released=%v active=%d",
				runnerCalls.Load(), replacementCalls.Load(), runnerSawReleased.Load(), runnerBufReleased.Load(), activeKeyCount(g))
		}
	})
}

func TestDetachedCallerTimeoutLosesBufferSafetyContrast(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Anti-pattern: spawning a detached goroutine to return on caller timeout
		// frees the borrowed buffer while the actor callback still runs and holds the key.
		gDetached := New[int](1, 1)
		entered := make(chan struct{})
		release := make(chan struct{})
		unblockDetached := sync.OnceFunc(func() { close(release) })
		defer unblockDetached()
		bgDone := make(chan error, 1)
		var detachedBufReleased, detachedSawReleased atomic.Bool

		detachCtx, cancelDetach := context.WithCancel(t.Context())
		defer cancelDetach()
		wrapperDone := make(chan error, 1)
		go func() {
			go func() {
				bgDone <- gDetached.Do(t.Context(), 1, func() error {
					close(entered)
					<-release
					detachedSawReleased.Store(detachedBufReleased.Load())
					return nil
				})
			}()
			var err error
			select {
			case err = <-bgDone:
			case <-detachCtx.Done():
				err = detachCtx.Err()
			}
			detachedBufReleased.Store(true)
			wrapperDone <- err
		}()

		expectClosed(t, entered, "detached callback entered")
		cancelDetach()
		expectRecvErr(t, wrapperDone, context.Canceled, "detached wrapper")
		if !detachedBufReleased.Load() {
			t.Fatal("detached wrapper did not release buffer on early return")
		}
		if err := gDetached.Do(t.Context(), 1, func() error { return nil }); !errors.Is(err, ErrBusy) {
			t.Fatalf("key 1 during detached callback error = %v, want ErrBusy", err)
		}
		unblockDetached()
		expectRecvErr(t, bgDone, nil, "detached background Do")
		gDetached.Stop()
		if !detachedSawReleased.Load() || activeKeyCount(gDetached) != 0 {
			t.Fatalf("detached contrast sawReleased=%v active=%d, want true and 0",
				detachedSawReleased.Load(), activeKeyCount(gDetached))
		}

		// Contract: calling Group.Do directly never detaches an in-flight callback,
		// so the borrowed buffer stays safe until Do returns.
		gDirect := New[int](1, 1)
		directEntered := make(chan struct{})
		directRelease := make(chan struct{})
		unblockDirect := sync.OnceFunc(func() { close(directRelease) })
		defer unblockDirect()
		directDone := make(chan error, 1)
		var directBufReleased, directSawReleased atomic.Bool

		directCtx, cancelDirect := context.WithCancel(t.Context())
		defer cancelDirect()
		go func() {
			err := gDirect.Do(directCtx, 1, func() error {
				close(directEntered)
				<-directRelease
				directSawReleased.Store(directBufReleased.Load())
				return nil
			})
			directBufReleased.Store(true)
			directDone <- err
		}()

		expectClosed(t, directEntered, "direct callback entered")
		cancelDirect()
		expectPending(t, directDone, "direct Do after cancel")
		if directBufReleased.Load() {
			t.Fatal("direct Do released buffer before callback finished")
		}
		unblockDirect()
		expectRecvErr(t, directDone, nil, "direct Do")
		gDirect.Stop()
		if directSawReleased.Load() || !directBufReleased.Load() || activeKeyCount(gDirect) != 0 {
			t.Fatalf("direct contract sawReleased=%v released=%v active=%d",
				directSawReleased.Load(), directBufReleased.Load(), activeKeyCount(gDirect))
		}
	})
}
