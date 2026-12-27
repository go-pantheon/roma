package space

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

const (
	lastSlotRoomID     int64 = 72
	lastSlotOwner      int64 = 1
	lastSlotKind       int64 = 3
	lastSlotCreatedAt  int64 = 100
	lastSlotApproveAt  int64 = 200
	lastSlotInitVer    int64 = 5
	lastSlotMemberBase int64 = 4095 // 4096 is space's record limit, used only as a single-resource contention example.
	lastSlotCandA      int64 = 5001
	lastSlotCandB      int64 = 5002
	lastSlotInvitee    int64 = 6001
)

func baseLastSlotMembers() []Member {
	members := make([]Member, lastSlotMemberBase)
	for i := range members {
		members[i] = Member{UID: int64(i + 1), JoinedAt: lastSlotCreatedAt}
	}
	return members
}

func seedLastSlotMemory() *memory {
	return &memory{
		value: State{
			ID:        lastSlotRoomID,
			Kind:      lastSlotKind,
			Owner:     lastSlotOwner,
			CreatedAt: lastSlotCreatedAt,
			Version:   lastSlotInitVer,
			Members:   baseLastSlotMembers(),
			Requests:  []int64{lastSlotCandA, lastSlotCandB},
			Invitees:  []int64{lastSlotInvitee},
		},
	}
}

func startLastSlotRuntime(t *testing.T, m *memory, report func(int64, error)) (*Runtime, *Activation) {
	t.Helper()
	if report == nil {
		report = func(_ int64, err error) { t.Error(err) }
	}
	r := NewRuntime(m, report)
	t.Cleanup(func() {
		if t.Failed() {
			_ = r.Stop(context.Background())
		}
	})
	a, err := r.Bind(t.Context(), lastSlotRoomID, false)
	require.NoError(t, err)
	return r, a
}

func recvBounded[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

func assertLastSlotState(t *testing.T, got State, wantMembers []Member, wantReqs []int64, wantVer int64) {
	t.Helper()
	require.Equal(t, lastSlotRoomID, got.ID)
	require.Equal(t, lastSlotKind, got.Kind)
	require.Equal(t, lastSlotOwner, got.Owner)
	require.Equal(t, lastSlotCreatedAt, got.CreatedAt)
	require.Equal(t, wantVer, got.Version)
	require.False(t, got.Closed)
	require.True(t, slices.Equal(wantMembers, got.Members), "members mismatch: len=%d want=%d", len(got.Members), len(wantMembers))
	require.True(t, slices.Equal(wantReqs, got.Requests), "requests=%v want=%v", got.Requests, wantReqs)
	require.True(t, slices.Equal([]int64{lastSlotInvitee}, got.Invitees), "invitees=%v want=[%d]", got.Invitees, lastSlotInvitee)
}

func assertMemoryCounts(t *testing.T, m *memory, wantGen, wantVer int64, wantWrites, wantReleases int) {
	t.Helper()
	m.Lock()
	defer m.Unlock()
	require.Equal(t, wantGen, m.generation)
	require.Equal(t, wantVer, m.value.Version)
	require.Equal(t, wantWrites, m.writes)
	require.Equal(t, wantReleases, m.releases)
}

func verifyLastSlotLifecycle(t *testing.T, r *Runtime, a *Activation, m *memory, winner, loser int64) {
	t.Helper()
	wantMembers := append(baseLastSlotMembers(), Member{UID: winner, JoinedAt: lastSlotApproveAt})
	wantReqs := []int64{loser}

	// Re-approving the admitted winner must be idempotent and leave state unchanged.
	s, err := r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: winner, Action: Approve}, lastSlotApproveAt+1)
	require.NoError(t, err)
	assertLastSlotState(t, s, wantMembers, wantReqs, lastSlotInitVer)

	// Before checkpointDelay elapses, only memory changed.
	time.Sleep(checkpointDelay / 2)
	synctest.Wait()
	assertMemoryCounts(t, m, 1, lastSlotInitVer, 0, 0)

	// After checkpointDelay, exactly one save persists the new member and version.
	time.Sleep(checkpointDelay)
	synctest.Wait()
	assertMemoryCounts(t, m, 1, lastSlotInitVer+1, 1, 0)

	require.NoError(t, r.Stop(t.Context()))
	assertMemoryCounts(t, m, 1, lastSlotInitVer+1, 1, 1)

	r2, a2 := startLastSlotRuntime(t, m, nil)
	require.Equal(t, int64(2), a2.Token().Epoch)
	s2, err := r2.Load(t.Context(), a2)
	require.NoError(t, err)
	assertLastSlotState(t, s2, wantMembers, wantReqs, lastSlotInitVer+1)
	require.NoError(t, r2.Stop(t.Context()))
	assertMemoryCounts(t, m, 2, lastSlotInitVer+1, 1, 2)
}

func TestLastSlotConcurrentApprove(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := seedLastSlotMemory()
		r, a := startLastSlotRuntime(t, m, nil)

		type outcome struct {
			target int64
			err    error
		}
		ready, release := make(chan struct{}, 2), make(chan struct{})
		results := make(chan outcome, 2)
		for _, target := range []int64{lastSlotCandA, lastSlotCandB} {
			go func() {
				ready <- struct{}{}
				<-release
				_, execErr := r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: target, Action: Approve}, lastSlotApproveAt)
				results <- outcome{target: target, err: execErr}
			}()
		}
		for range 2 {
			recvBounded(t, ready, "approver ready")
		}
		close(release)

		got := [2]outcome{recvBounded(t, results, "first approve"), recvBounded(t, results, "second approve")}
		var winner, loser int64
		for _, res := range got {
			switch {
			case res.err == nil && winner == 0:
				winner = res.target
			case res.err != nil && loser == 0:
				require.ErrorIs(t, res.err, ErrFull)
				loser = res.target
			default:
				t.Fatalf("unexpected concurrent approve outcomes: %+v", got)
			}
		}
		require.NotZero(t, winner)
		require.NotZero(t, loser)
		require.NotEqual(t, winner, loser)
		verifyLastSlotLifecycle(t, r, a, m, winner, loser)
	})
}

func TestLastSlotDeterministicWinners(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		winner, loser int64
	}{
		{name: "candidate_a", winner: lastSlotCandA, loser: lastSlotCandB},
		{name: "candidate_b", winner: lastSlotCandB, loser: lastSlotCandA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := seedLastSlotMemory()
				r, a := startLastSlotRuntime(t, m, nil)

				_, err := r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: tc.winner, Action: Approve}, lastSlotApproveAt)
				require.NoError(t, err)
				_, err = r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: tc.loser, Action: Approve}, lastSlotApproveAt)
				require.ErrorIs(t, err, ErrFull)
				verifyLastSlotLifecycle(t, r, a, m, tc.winner, tc.loser)
			})
		})
	}
}

func TestLastSlotCheckpointUnknown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := seedLastSlotMemory()
		reported := make(chan error, 2)
		r, a := startLastSlotRuntime(t, m, func(_ int64, err error) { reported <- err })

		_, err := r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: lastSlotCandA, Action: Approve}, lastSlotApproveAt)
		require.NoError(t, err)
		// Models only the unpersisted Save branch; ErrUnknown never proves non-write.
		m.Lock()
		m.fail = ownership.ErrUnknown
		m.Unlock()

		time.Sleep(checkpointDelay + time.Millisecond)
		synctest.Wait()
		require.ErrorIs(t, recvBounded(t, reported, "checkpoint error report"), ownership.ErrUnknown)

		r.mu.Lock()
		pinned := r.active[lastSlotRoomID] == a
		r.mu.Unlock()
		require.True(t, pinned)
		require.False(t, r.Valid(a))

		_, err = r.Execute(t.Context(), a, Command{ID: lastSlotRoomID, Actor: lastSlotOwner, Target: lastSlotCandB, Action: Approve}, lastSlotApproveAt+1)
		require.ErrorIs(t, err, ownership.ErrFenced)
		_, err = r.Bind(t.Context(), lastSlotRoomID, false)
		require.ErrorIs(t, err, ownership.ErrUnknown)
		require.ErrorIs(t, r.Stop(t.Context()), ownership.ErrUnknown)
		assertMemoryCounts(t, m, 1, lastSlotInitVer, 1, 0)

		m.Lock()
		durable := m.value.clone()
		m.Unlock()
		assertLastSlotState(t, durable, baseLastSlotMembers(), []int64{lastSlotCandA, lastSlotCandB}, lastSlotInitVer)
	})
}
