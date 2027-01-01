package space

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestIdleStoreErrorReportedOnce(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{
		"busy":            actor.ErrBusy,
		"wrapped_busy":    fmt.Errorf("store: %w", actor.ErrBusy),
		"stopped":         actor.ErrStopped,
		"wrapped_stopped": fmt.Errorf("store: %w", actor.ErrStopped),
	} {
		for _, op := range []string{"save", "release"} {
			t.Run(op+"/"+name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) { checkIdleStoreError(t, op, cause) })
			})
		}
	}
}

func checkIdleStoreError(t *testing.T, op string, cause error) {
	t.Helper()
	ctx := t.Context()
	m := &memory{value: New(42, 1, 1, 1)}
	wantVersion, wantReleases := int64(1), 0
	if op == "save" {
		m.fail = cause
	} else {
		m.releaseError = cause
		wantVersion, wantReleases = 2, 1
	}
	var reports []error
	r := NewRuntime(m, func(id int64, err error) {
		if id != 42 {
			t.Errorf("unexpected room %d", id)
		}
		reports = append(reports, err)
	})
	a := mustBind(t, r, 42)
	// Let an admitted command finish after disconnect, just before idle expiry.
	done := make(chan error, 1)
	err := r.host.Do(ctx, 42, func() error {
		go func() {
			_, err := r.Execute(ctx, a, Command{ID: 42, Actor: 2, Action: Request}, 2)
			done <- err
		}()
		expectQueued(t, done)
		r.Unbind(a)
		time.Sleep(idleDelay - checkpointDelay/2)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, <-done)
	assertMemoryCounts(t, m, 1, 1, 0, 0)

	// Idle must flush the pending request before the checkpoint timer fires.
	time.Sleep(checkpointDelay / 2)
	synctest.Wait()
	assertMemoryCounts(t, m, 1, wantVersion, 1, wantReleases)
	require.Len(t, reports, 1)
	require.Same(t, cause, reports[0])
	require.False(t, r.Valid(a))
	_, err = r.Bind(ctx, 42, false)
	require.ErrorIs(t, err, ownership.ErrUnknown)

	time.Sleep(idleDelay)
	synctest.Wait()
	require.Len(t, reports, 1)
	require.ErrorIs(t, r.Stop(ctx), ownership.ErrUnknown)
	require.Len(t, reports, 2)
	require.ErrorIs(t, reports[1], ownership.ErrUnknown)
	assertMemoryCounts(t, m, 1, wantVersion, 1, wantReleases)
}

type idleStore struct {
	*bindCancelStore
	cold      memory
	gate      chan struct{}
	releasing bool
}

func (s *idleStore) Acquire(ctx context.Context, id int64, create bool) (ownership.Token, State, error) {
	if id == 43 {
		return s.cold.Acquire(ctx, id, create)
	}
	return s.bindCancelStore.Acquire(ctx, id, create)
}

func (s *idleStore) Valid(token ownership.Token) bool {
	return s.bindCancelStore.Valid(token) || s.cold.Valid(token)
}

func (s *idleStore) Release(ctx context.Context, id int64, token ownership.Token, version int64) error {
	if id == 43 {
		return s.cold.Release(ctx, id, token, version)
	}
	if s.gate != nil {
		s.releasing = true
		<-s.gate
	}
	return s.bindCancelStore.Release(ctx, id, token, version)
}

func TestIdleReleaseSerializesRebind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		m := &idleStore{bindCancelStore: newBindCancelStore(), gate: make(chan struct{})}
		before := m.value.clone()
		resume := sync.OnceFunc(func() { close(m.gate) })
		defer resume()
		r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
		old := mustBind(t, r, 42)
		r.Unbind(old)
		time.Sleep(idleDelay)
		synctest.Wait()
		require.True(t, m.releasing)

		var next *Activation
		bound := make(chan error, 1)
		go func() {
			var err error
			next, err = r.Bind(ctx, 42, false)
			bound <- err
		}()
		expectQueued(t, bound)
		stale := make(chan error, 1)
		go func() {
			_, err := r.Execute(ctx, old, Command{ID: 42, Actor: 1, Action: Close}, 2)
			stale <- err
		}()
		expectQueued(t, stale)
		require.EqualValues(t, 1, m.acquires.Load())
		assertMemoryCounts(t, &m.memory, 1, 1, 0, 0)

		resume()
		require.NoError(t, <-bound)
		require.ErrorIs(t, <-stale, ownership.ErrFenced)
		require.Equal(t, old.Token(), m.releasedToken)
		require.EqualValues(t, 1, m.releasedVersion)
		require.EqualValues(t, 2, next.Token().Epoch)
		require.NotEqual(t, old.Token().ActivationID, next.Token().ActivationID)
		_, err := r.Load(ctx, old)
		require.ErrorIs(t, err, ownership.ErrFenced)
		state, err := r.Load(ctx, next)
		require.NoError(t, err)
		require.Equal(t, before, state)
		assertMemoryCounts(t, &m.memory, 2, 1, 0, 1)
		require.NoError(t, r.Stop(ctx))
		assertMemoryCounts(t, &m.memory, 2, 1, 0, 2)
	})
}

func TestIdleFullQueueRetriesOnlyHotRoom(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		m := &idleStore{bindCancelStore: newBindCancelStore()}
		// The two memory stores derive tokens from their generation alone.
		m.cold.value, m.cold.generation = New(43, 2, 1, 1), 10
		r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
		hot := mustBind(t, r, 42)
		reads := make(chan error, actorDepth-1)
		err := r.host.Do(ctx, 42, func() error {
			for range actorDepth - 1 {
				go func() {
					_, err := r.LoadDetail(ctx, hot, 1)
					reads <- err
				}()
			}
			expectQueued(t, reads)
			r.Unbind(hot)
			_, timer := r.host.SlotState(hot.slot)
			time.Sleep(30 * time.Second)
			synctest.Wait()
			_, timerAfter := r.host.SlotState(hot.slot)
			require.Same(t, timer, timerAfter)
			_, err := r.Bind(ctx, 42, false)
			require.ErrorIs(t, err, actor.ErrBusy)
			other := roomAddress(42)
			other.Scope = "other"
			require.NoError(t, r.doAddr(ctx, other, func() error { return nil }))
			require.NoError(t, r.List(ctx, 42, func() error { return nil }))
			cold, err := r.Bind(ctx, 43, false)
			require.NoError(t, err)
			state, err := r.Load(ctx, cold)
			require.NoError(t, err)
			require.Equal(t, m.cold.value, state)
			return nil
		})
		require.NoError(t, err)
		for range actorDepth - 1 {
			require.NoError(t, <-reads)
		}
		time.Sleep(time.Second - time.Millisecond)
		synctest.Wait()
		assertMemoryCounts(t, &m.memory, 1, 1, 0, 0)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		assertMemoryCounts(t, &m.memory, 1, 1, 0, 1)
		require.Zero(t, m.cold.releases)
		require.NoError(t, r.Stop(ctx))
		require.Equal(t, 1, m.cold.releases)
	})
}

func TestIdleStoppedQueueLeavesReleaseToStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := &memory{value: New(42, 1, 1, 1)}
		r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
		r.Unbind(mustBind(t, r, 42))
		r.host.StopGroup()
		time.Sleep(idleDelay + time.Second)
		synctest.Wait()
		assertMemoryCounts(t, m, 1, 1, 0, 0)
		require.NoError(t, r.Stop(t.Context()))
		assertMemoryCounts(t, m, 1, 1, 0, 1)
	})
}
