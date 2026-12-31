package guild

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/description"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

func httpReadyCode(t *testing.T, rt *Runtime) int {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/guild-readyz", nil)
	rt.ReadyHTTP(w, req)
	return w.Code
}

func waitCondition(t *testing.T, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestHealthInitialUnverifiedAndNilProbe(t *testing.T) {
	t.Parallel()

	t.Run("nil_probe_never_ready", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-nil-probe")
		store := newMemoryStore(node)
		rt := NewWithProbe(store, node, nil, HealthOptions{})
		defer func() { _ = rt.Stop(t.Context()) }()

		require.False(t, rt.Ready())
		require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))
		_, err := rt.Bind(t.Context(), 72, 17, 1, true)
		require.ErrorIs(t, err, ErrDependencyUnavailable)
		require.Zero(t, store.acquires)
	})

	t.Run("blocks_until_first_online_probe_succeeds", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-unverified")
		store := newMemoryStore(node)
		gate := make(chan struct{})
		rt := NewWithProbe(store, node, func(ctx context.Context) error {
			select {
			case <-gate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, HealthOptions{
			Interval:  10 * time.Millisecond,
			Timeout:   200 * time.Millisecond,
			Freshness: time.Second,
			InitialOK: false,
		})
		defer func() { _ = rt.Stop(t.Context()) }()

		require.False(t, rt.Ready())
		require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))
		_, err := rt.Bind(t.Context(), 72, 17, 1, true)
		require.ErrorIs(t, err, ErrDependencyUnavailable)
		require.Zero(t, store.acquires)

		close(gate)
		waitCondition(t, rt.Ready, "timed out waiting for initial probe success")
		require.Equal(t, http.StatusOK, httpReadyCode(t, rt))

		b, err := rt.Bind(t.Context(), 72, 17, 1, true)
		require.NoError(t, err)
		b.Close()
	})
}

func TestHealthDegradeRecoverExistingStreamAndNewBind(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-health")
	store := newMemoryStore(node)

	var probeOK atomic.Bool
	probeOK.Store(true)
	rt := NewWithProbe(store, node, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !probeOK.Load() {
			return errCollectionFailed
		}
		return nil
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: false,
	})
	defer func() { _ = rt.Stop(t.Context()) }()

	waitCondition(t, rt.Ready, "initial ready")
	ctx := t.Context()

	b, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	defer b.Close()
	raw, err := b.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)
	require.Equal(t, CodeOK, decodeReplyForTest(t, raw).code)

	// Degrade dependency: shared node stays valid, /guild-readyz becomes 503.
	probeOK.Store(false)
	waitCondition(t, func() bool { return !rt.Ready() }, "degraded")
	require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))
	require.True(t, node.Valid(), "ordinary probe failure must not retire shared node")
	require.True(t, b.Valid(), "existing binding stays valid while degraded")

	// Existing stream returns code=5 without mutating state or dropping binding.
	savesBefore := store.saves
	raw, err = b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	require.Equal(t, []byte{WireVersion, CodeUnavailable}, raw)

	raw, err = b.Execute(ctx, SeqApply, []byte{1})
	require.NoError(t, err)
	require.Equal(t, []byte{WireVersion, CodeUnavailable}, raw)
	require.Equal(t, savesBefore, store.saves)

	// New Bind (cold create on another guild ID and resident bind on guild 72) rejected unexecuted.
	acquiresBefore := store.acquires
	_, err = rt.Bind(ctx, 73, 18, 2, true)
	require.ErrorIs(t, err, ErrDependencyUnavailable)
	_, err = rt.Bind(ctx, 72, 18, 2, false)
	require.ErrorIs(t, err, ErrDependencyUnavailable)
	require.Equal(t, acquiresBefore, store.acquires)

	// Recover dependency: /guild-readyz returns 200, existing stream & new Bind succeed.
	probeOK.Store(true)
	waitCondition(t, rt.Ready, "recovered")
	require.Equal(t, http.StatusOK, httpReadyCode(t, rt))

	raw, err = b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	rep := decodeReplyForTest(t, raw)
	require.Equal(t, CodeOK, rep.code)
	require.Equal(t, int64(1), rep.snapshotV)

	b73, err := rt.Bind(ctx, 73, 18, 2, true)
	require.NoError(t, err)
	b73.Close()
}

func TestHealthInActorRecheckBlocksQueuedCommand(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-inactor")
	store := newMemoryStore(node)

	var probeOK atomic.Bool
	probeOK.Store(true)
	rt := NewWithProbe(store, node, func(context.Context) error {
		if !probeOK.Load() {
			return errAuthFailed
		}
		return nil
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	defer func() { _ = rt.Stop(t.Context()) }()

	ctx := t.Context()
	b1, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	defer b1.Close()
	_, err = b1.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)

	// Bind both b2 and b3 before blocking the actor.
	b2, err := rt.Bind(ctx, 72, 18, 2, false)
	require.NoError(t, err)
	defer b2.Close()

	b3, err := rt.Bind(ctx, 72, 19, 3, false)
	require.NoError(t, err)
	defer b3.Close()

	inSave := make(chan struct{})
	releaseSave := make(chan struct{})
	var releaseOnce sync.Once
	unblockSave := func() { releaseOnce.Do(func() { close(releaseSave) }) }
	defer unblockSave()

	var blockFirstSave atomic.Bool
	blockFirstSave.Store(true)
	store.onSave = func(saveCtx context.Context, _ int64, _ int64, _ bson.M) error {
		if blockFirstSave.Swap(false) {
			close(inSave)
			select {
			case <-releaseSave:
			case <-saveCtx.Done():
				return saveCtx.Err()
			}
		}
		return nil
	}

	// Command 1 holds the actor for guild 72 while in store.Save.
	cmd1Done := make(chan error, 1)
	go func() {
		_, execErr := b2.Execute(ctx, SeqApply, []byte{1})
		cmd1Done <- execErr
	}()
	select {
	case <-inSave:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for command 1 to enter Save")
	}

	// Command 2 (SeqDetail) passes the pre-actor health check while healthy and
	// increments b3.a.readers before queuing on guild 72's actor behind command 1.
	type res struct {
		raw []byte
		err error
	}
	cmd2Done := make(chan res, 1)
	go func() {
		raw, execErr := b3.Execute(ctx, SeqDetail, []byte{1})
		cmd2Done <- res{raw: raw, err: execErr}
	}()
	waitCondition(t, func() bool { return b3.a.Count() == 1 }, "command 2 did not pass pre-actor check and queue")

	// Degrade dependency while command 2 is queued inside the actor.
	probeOK.Store(false)
	waitCondition(t, func() bool { return !rt.Ready() }, "degraded while queued")
	unblockSave()

	select {
	case err = <-cmd1Done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for command 1")
	}
	select {
	case r2 := <-cmd2Done:
		require.NoError(t, r2.err)
		require.Equal(t, []byte{WireVersion, CodeUnavailable}, r2.raw)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for command 2")
	}
}

func TestHealthFreshnessExpiryAndRecovery(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-stale")
	store := newMemoryStore(node)

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	allowNext := make(chan struct{})
	var calls atomic.Int32
	rt := NewWithProbe(store, node, func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return nil
		}
		select {
		case <-allowNext:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   2 * time.Second,
		Freshness: 5 * time.Second,
		InitialOK: false,
		Now:       nowFn,
	})
	defer func() { _ = rt.Stop(t.Context()) }()

	waitCondition(t, rt.Ready, "initial fresh probe")
	ctx := t.Context()
	b, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	defer b.Close()
	_, err = b.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)

	// Advance clock past freshness window while next probe is stalled.
	advance(6 * time.Second)
	require.False(t, rt.Ready())
	require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))

	_, err = rt.Bind(ctx, 73, 18, 2, true)
	require.ErrorIs(t, err, ErrDependencyUnavailable)
	raw, err := b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	require.Equal(t, []byte{WireVersion, CodeUnavailable}, raw)

	// Unblock probe so a fresh check succeeds at current clock.
	close(allowNext)
	waitCondition(t, rt.Ready, "fresh recovery")
	require.Equal(t, http.StatusOK, httpReadyCode(t, rt))
	raw, err = b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	require.Equal(t, CodeOK, decodeReplyForTest(t, raw).code)
}

func TestHealthLateSuccessAfterTimeoutRejected(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-late-nil")
	store := newMemoryStore(node)

	var lateReturn atomic.Bool
	lateReturn.Store(true)
	var attempts atomic.Int32
	rt := NewWithProbe(store, node, func(ctx context.Context) error {
		attempts.Add(1)
		if lateReturn.Load() {
			// Wait until per-probe context expires, then erroneously return nil.
			<-ctx.Done()
			return nil
		}
		return nil
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   25 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: false,
	})
	defer func() { _ = rt.Stop(t.Context()) }()

	waitCondition(t, func() bool { return attempts.Load() >= 2 }, "wait timed-out late-nil probes")
	require.False(t, rt.Ready(), "late nil after probe timeout must never mark healthy")
	require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))
	_, err := rt.Bind(t.Context(), 72, 17, 1, true)
	require.ErrorIs(t, err, ErrDependencyUnavailable)

	// Once a timely probe returns nil before deadline, runtime becomes ready.
	lateReturn.Store(false)
	waitCondition(t, rt.Ready, "timely recovery after late-nil")
	require.Equal(t, http.StatusOK, httpReadyCode(t, rt))
}

type blockingAcquireStore struct {
	*memoryStore
	onAcquire func(ctx context.Context, id int64, create bson.M) error
}

func (s *blockingAcquireStore) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if s.onAcquire != nil {
		if err := s.onAcquire(ctx, id, create); err != nil {
			return ownership.Token{}, nil, err
		}
	}
	return s.memoryStore.Acquire(ctx, id, create)
}

func TestHealthConcurrentColdAcquireAndDegradedBind(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-cold-overlap")
	base := newMemoryStore(node)
	inAcquire := make(chan struct{})
	releaseAcquire := make(chan struct{})
	var releaseOnce sync.Once
	unblockAcquire := func() { releaseOnce.Do(func() { close(releaseAcquire) }) }

	var blockFirst atomic.Bool
	blockFirst.Store(true)
	store := &blockingAcquireStore{
		memoryStore: base,
		onAcquire: func(ctx context.Context, _ int64, _ bson.M) error {
			if blockFirst.Swap(false) {
				close(inAcquire)
				select {
				case <-releaseAcquire:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	var probeOK atomic.Bool
	probeOK.Store(true)
	rt := NewWithProbe(store, node, func(context.Context) error {
		if !probeOK.Load() {
			return errCollectionFailed
		}
		return nil
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	defer func() { _ = rt.Stop(t.Context()) }()
	defer unblockAcquire()

	type bindRes struct {
		b   *Binding
		err error
	}
	coldDone := make(chan bindRes, 1)
	go func() {
		b, err := rt.Bind(t.Context(), 72, 17, 1, true)
		coldDone <- bindRes{b: b, err: err}
	}()
	select {
	case <-inAcquire:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cold Acquire to start")
	}

	// Degrade while guild 72's cold Acquire is still in-flight (published == false).
	probeOK.Store(false)
	waitCondition(t, func() bool { return !rt.Ready() }, "wait degraded during cold Acquire")

	// Concurrent unexecuted same-ID Binds must return ErrDependencyUnavailable (never ErrFenced)
	// both while Acquire is blocked and across the exact moment Acquire publishes a.token.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := rt.Bind(t.Context(), 72, int64(20+idx), 2, idx%2 == 0)
			errCh <- err
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	unblockAcquire()
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.ErrorIs(t, err, ErrDependencyUnavailable)
		require.NotErrorIs(t, err, ownership.ErrFenced)
	}

	select {
	case res := <-coldDone:
		require.NoError(t, res.err)
		require.NotNil(t, res.b)
		// Published binding stays valid and returns code=5 while degraded.
		raw, err := res.b.Execute(t.Context(), SeqDetail, []byte{1})
		require.NoError(t, err)
		require.Equal(t, []byte{WireVersion, CodeUnavailable}, raw)
		res.b.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cold Bind to finish")
	}
	require.Equal(t, 1, base.acquires, "degraded same-ID binds must never trigger extra Acquire")
}

func TestHealthUnpublishedColdAcquireUnknownRemainsConservative(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-cold-unknown")
	base := newMemoryStore(node)
	inAcquire := make(chan struct{})
	releaseAcquire := make(chan struct{})
	var releaseOnce sync.Once
	unblockAcquire := func() { releaseOnce.Do(func() { close(releaseAcquire) }) }

	var blockFirst atomic.Bool
	blockFirst.Store(true)
	store := &blockingAcquireStore{
		memoryStore: base,
		onAcquire: func(ctx context.Context, _ int64, _ bson.M) error {
			if blockFirst.Swap(false) {
				close(inAcquire)
				select {
				case <-releaseAcquire:
					return ownership.ErrUnknown
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	var probeOK atomic.Bool
	probeOK.Store(true)
	rt := NewWithProbe(store, node, func(context.Context) error {
		if !probeOK.Load() {
			return errCollectionFailed
		}
		return nil
	}, HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	defer func() { _ = rt.Stop(t.Context()) }()
	defer unblockAcquire()

	coldDone := make(chan error, 1)
	go func() {
		_, err := rt.Bind(t.Context(), 72, 17, 1, true)
		coldDone <- err
	}()
	select {
	case <-inAcquire:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cold Acquire")
	}

	probeOK.Store(false)
	waitCondition(t, func() bool { return !rt.Ready() }, "degraded")

	// While unpublished & healthy node, second Bind sees ErrDependencyUnavailable.
	_, err := rt.Bind(t.Context(), 72, 18, 2, false)
	require.ErrorIs(t, err, ErrDependencyUnavailable)

	// First Acquire fails with ErrUnknown -> pins retired=true while published=false.
	unblockAcquire()
	select {
	case err = <-coldDone:
		require.ErrorIs(t, err, ownership.ErrUnknown)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unknown Acquire")
	}

	// Second Bind MUST now report ErrUnknown (not ErrDependencyUnavailable or ErrFenced).
	_, err = rt.Bind(t.Context(), 72, 18, 2, false)
	require.ErrorIs(t, err, ownership.ErrUnknown)

	// After probe recovery, pinned key stays ErrUnknown.
	probeOK.Store(true)
	waitCondition(t, rt.Ready, "recovered")
	_, err = rt.Bind(t.Context(), 72, 18, 2, false)
	require.ErrorIs(t, err, ownership.ErrUnknown)
}

func TestHealthGlobalRetireUnknownWriteAndStaleTokenNeverUnfrozen(t *testing.T) {
	t.Parallel()

	t.Run("global_retire_not_unfrozen_by_probe_recovery", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-retire")
		store := newMemoryStore(node)
		var probeOK atomic.Bool
		probeOK.Store(true)
		rt := NewWithProbe(store, node, func(context.Context) error {
			if !probeOK.Load() {
				return errCollectionFailed
			}
			return nil
		}, HealthOptions{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond, Freshness: 500 * time.Millisecond, InitialOK: true})
		defer func() { _ = rt.Stop(t.Context()) }()

		b, err := rt.Bind(t.Context(), 72, 17, 1, true)
		require.NoError(t, err)
		defer b.Close()

		probeOK.Store(false)
		waitCondition(t, func() bool { return !rt.Ready() }, "degraded")

		// Global node retires while degraded.
		node.Retire()

		// Probe recovers, but retired node MUST stay fenced and /guild-readyz stays 503.
		probeOK.Store(true)
		time.Sleep(40 * time.Millisecond)
		require.False(t, rt.Ready())
		require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))

		_, err = rt.Bind(t.Context(), 73, 18, 2, true)
		require.ErrorIs(t, err, ownership.ErrFenced)
		require.NotErrorIs(t, err, ErrDependencyUnavailable)

		_, err = b.Execute(t.Context(), SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)
	})

	t.Run("unknown_write_pinned_key_not_unfrozen_by_probe_recovery", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-unknown")
		store := newMemoryStore(node)
		var probeOK atomic.Bool
		probeOK.Store(true)
		rt := NewWithProbe(store, node, func(context.Context) error {
			if !probeOK.Load() {
				return errCollectionFailed
			}
			return nil
		}, HealthOptions{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond, Freshness: 500 * time.Millisecond, InitialOK: true})
		defer func() { _ = rt.Stop(t.Context()) }()

		ctx := t.Context()
		b, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		defer b.Close()

		store.onSave = func(context.Context, int64, int64, bson.M) error {
			return ownership.ErrUnknown
		}
		_, err = b.Execute(ctx, SeqCreate, []byte{1})
		require.ErrorIs(t, err, ownership.ErrUnknown)
		store.onSave = nil

		// Degrade probe: pinned key 72 MUST still report ErrUnknown (not ErrDependencyUnavailable).
		probeOK.Store(false)
		waitCondition(t, func() bool { return !rt.Ready() }, "degraded")
		_, err = rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrUnknown)
		_, err = b.Execute(ctx, SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)

		// Recover probe: pinned key 72 remains frozen, while healthy key 73 works.
		probeOK.Store(true)
		waitCondition(t, rt.Ready, "recovered")
		_, err = rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrUnknown)
		_, err = b.Execute(ctx, SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)

		b73, err := rt.Bind(ctx, 73, 18, 2, true)
		require.NoError(t, err)
		b73.Close()
	})

	t.Run("invalidated_token_rejected_after_probe_recovery", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-stale-tok")
		store := newMemoryStore(node)
		var probeOK atomic.Bool
		probeOK.Store(true)
		rt := NewWithProbe(store, node, func(context.Context) error {
			if !probeOK.Load() {
				return errCollectionFailed
			}
			return nil
		}, HealthOptions{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond, Freshness: 500 * time.Millisecond, InitialOK: true})
		defer func() { _ = rt.Stop(t.Context()) }()

		ctx := t.Context()
		b, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		defer b.Close()

		probeOK.Store(false)
		waitCondition(t, func() bool { return !rt.Ready() }, "degraded")

		// Revoke token in store while degraded.
		store.mu.Lock()
		delete(store.held, 72)
		store.mu.Unlock()

		// While degraded, invalid token must still fail with ErrFenced (not code=5 / ErrDependencyUnavailable).
		_, err = b.Execute(ctx, SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)
		_, err = rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrFenced)

		// After recovery, old binding with revoked token stays fenced.
		probeOK.Store(true)
		waitCondition(t, rt.Ready, "recovered")
		_, err = b.Execute(ctx, SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)
	})
}

func TestHealthStopCancelsBlockedProbeAndWaits(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-stop")
	store := newMemoryStore(node)

	started := make(chan struct{})
	exited := make(chan struct{})
	rt := NewWithProbe(store, node, func(ctx context.Context) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-ctx.Done()
		close(exited)
		return ctx.Err()
	}, HealthOptions{
		Interval:  time.Second,
		Timeout:   5 * time.Second,
		Freshness: 10 * time.Second,
		InitialOK: false,
	})

	<-started
	require.NoError(t, rt.Stop(t.Context()))
	select {
	case <-exited:
	default:
		t.Fatal("Stop returned before blocked probe exited")
	}
	require.False(t, rt.Ready())
}

// dynamicGuildDeployment serves live programmable replies to MongoDB commands
// so production background probes can test auth/UUID/index drift & recovery.
type dynamicGuildDeployment struct {
	*drivertest.MockDeployment

	mu           sync.Mutex
	mode         string // "ok", "auth_drift", "uuid_drift", "index_drift"
	uuid         [16]byte
	disconnects  atomic.Int32
	postDisconn  atomic.Int32
	probeStarted atomic.Int32
}

func newDynamicGuildDeployment(uuid [16]byte) *dynamicGuildDeployment {
	d := &dynamicGuildDeployment{
		MockDeployment: drivertest.NewMockDeployment(),
		mode:           "ok",
		uuid:           uuid,
	}
	d.enqueueHealthyProbe()
	return d
}

func (d *dynamicGuildDeployment) setMode(mode string) {
	d.mu.Lock()
	d.mode = mode
	d.mu.Unlock()
}

func (d *dynamicGuildDeployment) enqueueHealthyProbe() {
	d.AddResponses(
		guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
		guildCollectionsReply(d.uuid),
		guildIndexesReply(),
		guildCollectionsReply(d.uuid),
	)
}

func (d *dynamicGuildDeployment) SelectServer(ctx context.Context, sel description.ServerSelector) (driver.Server, error) {
	if d.disconnects.Load() > 0 {
		d.postDisconn.Add(1)
		return nil, mongo.ErrClientDisconnected
	}
	return d.MockDeployment.SelectServer(ctx, sel)
}

func (d *dynamicGuildDeployment) Disconnect(ctx context.Context) error {
	d.disconnects.Add(1)
	return d.MockDeployment.Disconnect(ctx)
}

//nolint:paralleltest // mutates process env and default slog logger.
func TestProductionBackgroundProbeDriftRecoveryAndSanitizedLogs(t *testing.T) {
	uuid := testGuildUUIDBytes()
	otherUUID := [16]byte{0xfe}
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	var (
		logMu  sync.Mutex
		logBuf bytes.Buffer
	)
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil)))
	defer slog.SetDefault(prev)

	var primaryCmds []string
	primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
	node := newFakeNode("boot-prod-health")
	dep := newDynamicGuildDeployment(uuid)

	configure := func(opts *options.ClientOptions) error {
		opts.Auth = nil
		opts.SetMonitor(&event.CommandMonitor{
			Started: func(_ context.Context, e *event.CommandStartedEvent) {
				if e.CommandName == "connectionStatus" {
					n := dep.probeStarted.Add(1)
					if n == 1 {
						return // startup check replies already enqueued
					}
					dep.mu.Lock()
					mode := dep.mode
					dep.mu.Unlock()
					switch mode {
					case "ok":
						dep.enqueueHealthyProbe()
					case "auth_drift":
						dep.AddResponses(guildAuthReply(RuntimeUser, AuthSource, append(
							exactGuildPrivileges(),
							bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"dropCollection"}},
						)))
					case "uuid_drift":
						dep.AddResponses(
							guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
							guildCollectionsReply(otherUUID),
						)
					case "index_drift":
						dep.AddResponses(
							guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
							guildCollectionsReply(uuid),
							bson.D{
								{Key: "ok", Value: 1},
								{Key: "cursor", Value: bson.D{
									{Key: "id", Value: int64(0)},
									{Key: "ns", Value: DatabaseName + "." + CollectionName},
									{Key: "firstBatch", Value: bson.A{bson.D{
										{Key: "v", Value: int32(2)},
										{Key: "key", Value: bson.D{{Key: "leader", Value: int32(1)}}},
										{Key: "name", Value: "leader_1"},
									}}},
								}},
							},
						)
					}
				}
			},
		})
		return xoptions.SetInternalClientOptions(opts, "deployment", dep)
	}

	rt, cleanup, err := openProductionWithHealth(primaryDB, node, configure, HealthOptions{
		Interval:  15 * time.Millisecond,
		Timeout:   200 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	require.NoError(t, err)
	require.True(t, rt.Ready())
	require.Equal(t, http.StatusOK, httpReadyCode(t, rt))

	for _, drift := range []struct {
		mode   string
		reason string
	}{
		{"auth_drift", `"reason":"auth"`},
		{"uuid_drift", `"reason":"collection"`},
		{"index_drift", `"reason":"index"`},
	} {
		dep.setMode(drift.mode)
		waitCondition(t, func() bool { return !rt.Ready() }, "wait degrade "+drift.mode)
		require.Equal(t, http.StatusServiceUnavailable, httpReadyCode(t, rt))
		require.True(t, node.Valid(), "drift %s must not retire node", drift.mode)

		dep.setMode("ok")
		waitCondition(t, rt.Ready, "wait recover "+drift.mode)
		require.Equal(t, http.StatusOK, httpReadyCode(t, rt))

		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		require.Contains(t, logged, drift.reason)
		require.Contains(t, logged, "guild dependency recovered")
	}

	cleanup()
	require.Equal(t, int32(1), dep.disconnects.Load())
	require.Zero(t, dep.postDisconn.Load(), "probe goroutine must exit before client disconnect")
	require.Empty(t, primaryCmds)

	logMu.Lock()
	finalLog := logBuf.String()
	logMu.Unlock()
	for _, secret := range []string{testGuildSecret, testGuildUUIDHex, "mongo-0", "pantheon_guild:"} {
		require.NotContains(t, finalLog, secret)
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
