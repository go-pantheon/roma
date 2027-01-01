package space

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

const bindCancelRoomID int64 = 42

type bindCancelStore struct {
	memory
	acquires        atomic.Int32
	projects        atomic.Int32
	onAcquire       func(ctx context.Context, attempt int32) error
	onProject       func(ctx context.Context, call int32)
	releasedToken   ownership.Token
	releasedVersion int64
}

func (s *bindCancelStore) Acquire(ctx context.Context, id int64, create bool) (ownership.Token, State, error) {
	n := s.acquires.Add(1)
	if s.onAcquire != nil {
		if err := s.onAcquire(ctx, n); err != nil {
			return ownership.Token{}, State{}, err
		}
	}
	return s.memory.Acquire(ctx, id, create)
}

func (s *bindCancelStore) Project(ctx context.Context, t ownership.Token, v State) {
	n := s.projects.Add(1)
	if s.onProject != nil {
		s.onProject(ctx, n)
	}
	s.memory.Project(ctx, t, v)
}

func (s *bindCancelStore) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	err := s.memory.Release(ctx, id, t, version)
	if err == nil {
		s.Lock()
		s.releasedToken = t
		s.releasedVersion = version
		s.Unlock()
	}
	return err
}

func newBindCancelStore() *bindCancelStore {
	s := &bindCancelStore{}
	s.value = New(bindCancelRoomID, 1, 2, 100)
	return s
}

func snapshotRuntimeSlot(r *Runtime) (a *Activation, activeCount, refs int, hasIdle bool) {
	slot := r.host.Lookup(bindCancelRoomID)
	activeCount = r.host.ActiveCount()
	if slot != nil {
		a = slot.State.owner
		var idle *time.Timer
		refs, idle = r.host.SlotState(slot)
		hasIdle = idle != nil
	}
	return a, activeCount, refs, hasIdle
}

func activationHasRepair(t *testing.T, r *Runtime, a *Activation) bool {
	t.Helper()
	var hasRepair bool
	err := r.host.Do(t.Context(), a.slot.ID, func() error {
		hasRepair = a.slot.State.repair != nil
		return nil
	})
	require.NoError(t, err)
	return hasRepair
}

func snapshotReleaseState(s *bindCancelStore) (releases int, tok ownership.Token, ver int64) {
	s.Lock()
	defer s.Unlock()
	return s.releases, s.releasedToken, s.releasedVersion
}

func setupProjectCancel(t *testing.T) (*Runtime, *bindCancelStore, *Activation, ownership.Token) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := newBindCancelStore()
	store.onProject = func(_ context.Context, call int32) {
		if call == 1 {
			cancel()
		}
	}
	r := NewRuntime(store, func(_ int64, err error) { t.Error(err) })

	a, err := r.Bind(ctx, bindCancelRoomID, false)
	require.Nil(t, a)
	require.ErrorIs(t, err, context.Canceled)

	resident, activeCount, refs, hasIdle := snapshotRuntimeSlot(r)
	require.NotNil(t, resident)
	require.Equal(t, 1, activeCount)
	require.Zero(t, refs)
	require.True(t, hasIdle)
	require.Zero(t, r.host.ColdLen())
	require.True(t, activationHasRepair(t, r, resident))

	origToken := resident.Token()
	require.NotEqual(t, ownership.Token{}, origToken)
	releases, _, _ := snapshotReleaseState(store)
	require.Zero(t, releases)
	require.Equal(t, int32(1), store.acquires.Load())
	require.Equal(t, int32(1), store.projects.Load())
	return r, store, resident, origToken
}

func assertIdleUnloadAndStop(t *testing.T, r *Runtime, store *bindCancelStore, resident *Activation, origToken ownership.Token, wantProjects int32) {
	t.Helper()
	time.Sleep(idleDelay + time.Second)
	synctest.Wait()

	afterSlot, activeCount, _, _ := snapshotRuntimeSlot(r)
	require.Nil(t, afterSlot)
	require.Zero(t, activeCount)
	require.False(t, r.Valid(resident))
	require.False(t, activationHasRepair(t, r, resident))

	releases, relTok, relVer := snapshotReleaseState(store)
	require.Equal(t, 1, releases)
	require.Equal(t, origToken, relTok)
	require.Equal(t, int64(1), relVer)

	projectsAfterUnload := store.projects.Load()
	if wantProjects > 0 {
		require.Equal(t, wantProjects, projectsAfterUnload)
	}
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	require.Equal(t, projectsAfterUnload, store.projects.Load())

	require.NoError(t, r.Stop(t.Context()))
	releases, _, _ = snapshotReleaseState(store)
	require.Equal(t, 1, releases)
}

func testBindCancelAcquireCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := newBindCancelStore()
	store.onAcquire = func(c context.Context, attempt int32) error {
		if attempt == 1 {
			cancel()
			return c.Err()
		}
		return nil
	}
	r := NewRuntime(store, func(_ int64, err error) { t.Error(err) })

	a, err := r.Bind(ctx, bindCancelRoomID, false)
	require.Nil(t, a)
	require.ErrorIs(t, err, context.Canceled)

	got, activeCount, _, _ := snapshotRuntimeSlot(r)
	require.Nil(t, got)
	require.Zero(t, activeCount)
	require.Zero(t, r.host.ColdLen())

	rebound, err := r.Bind(t.Context(), bindCancelRoomID, false)
	require.NoError(t, err)
	require.NotNil(t, rebound)
	require.Equal(t, int32(2), store.acquires.Load())
	require.Equal(t, int64(1), rebound.Token().Epoch)

	state, err := r.Load(t.Context(), rebound)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.Version)

	require.NoError(t, r.Stop(t.Context()))
	releases, tok, ver := snapshotReleaseState(store)
	require.Equal(t, 1, releases)
	require.Equal(t, rebound.Token(), tok)
	require.Equal(t, int64(1), ver)
}

func testBindCancelAcquireUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store := newBindCancelStore()
	store.onAcquire = func(_ context.Context, attempt int32) error {
		if attempt == 1 {
			cancel()
			return ownership.ErrUnknown
		}
		return nil
	}
	var reported error
	r := NewRuntime(store, func(_ int64, err error) { reported = err })

	a, err := r.Bind(ctx, bindCancelRoomID, false)
	require.Nil(t, a)
	require.ErrorIs(t, err, ownership.ErrUnknown)

	pinned, activeCount, _, _ := snapshotRuntimeSlot(r)
	require.NotNil(t, pinned)
	require.True(t, pinned.slot.Retired.Load())
	require.Equal(t, 1, activeCount)
	require.Zero(t, r.host.ColdLen())

	again, err := r.Bind(t.Context(), bindCancelRoomID, false)
	require.Nil(t, again)
	require.ErrorIs(t, err, ownership.ErrUnknown)
	require.Equal(t, int32(1), store.acquires.Load())

	require.ErrorIs(t, r.Stop(t.Context()), ownership.ErrUnknown)
	require.ErrorIs(t, reported, ownership.ErrUnknown)
	releases, _, _ := snapshotReleaseState(store)
	require.Zero(t, releases)
	require.Equal(t, int32(1), store.acquires.Load())
}

func testBindCancelProjectEarlyReconnect(t *testing.T) {
	r, store, resident, origToken := setupProjectCancel(t)

	time.Sleep(idleDelay - time.Second)
	synctest.Wait()

	rebound, err := r.Bind(t.Context(), bindCancelRoomID, false)
	require.NoError(t, err)
	require.Same(t, resident, rebound)
	require.Equal(t, origToken, rebound.Token())
	require.Equal(t, int32(1), store.acquires.Load())

	_, _, refs, hasIdle := snapshotRuntimeSlot(r)
	require.Equal(t, 1, refs)
	require.False(t, hasIdle)

	state, err := r.Load(t.Context(), rebound)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.Version)

	// Old idle timer deadline must not release the reconnected activation.
	time.Sleep(2 * time.Second)
	synctest.Wait()
	releases, _, _ := snapshotReleaseState(store)
	require.Zero(t, releases)
	require.True(t, r.Valid(rebound))

	r.Unbind(rebound)
	assertIdleUnloadAndStop(t, r, store, resident, origToken, 0)
}

func TestBindCancelDuringAcquire(t *testing.T) {
	t.Parallel()

	t.Run("canceled deletes reservation and reconnect reacquires", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testBindCancelAcquireCanceled)
	})

	t.Run("unknown pins retired slot and blocks reconnect and stop release", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testBindCancelAcquireUnknown)
	})
}

func TestBindCancelDuringProject(t *testing.T) {
	t.Parallel()

	t.Run("no reconnect expires idle releases once and clears repair before stop", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, store, resident, origToken := setupProjectCancel(t)
			assertIdleUnloadAndStop(t, r, store, resident, origToken, 1)
		})
	})

	t.Run("early reconnect reuses pointer token version and cancels old idle timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testBindCancelProjectEarlyReconnect)
	})
}
