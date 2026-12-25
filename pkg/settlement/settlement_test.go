package settlement

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type lostReply struct {
	row  Result
	fail bool
}

func (r *lostReply) InsertIfAbsent(_ context.Context, v Result) error {
	if !r.fail && r.row.MatchID == 0 {
		r.row = v
	}
	return context.DeadlineExceeded
}
func (r *lostReply) Get(ctx context.Context, id int64) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if id != r.row.MatchID {
		return Result{}, ErrNotFound
	}
	return r.row, nil
}

func TestSettle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := &lostReply{fail: true}
	s := NewService(repo)
	a := Agreement{MatchID: 17, PlayerA: 3, PlayerB: 4, Winner: 4, Points: 10}
	got, err := s.Settle(ctx, a)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, got)
	repo.fail = false
	got, err = s.Settle(ctx, a)
	require.NoError(t, err)
	require.Equal(t, int64(-10), got.DeltaA)
	require.Equal(t, int64(10), got.DeltaB)
	again, err := NewService(repo).Settle(ctx, a)
	require.NoError(t, err)
	require.Equal(t, got, again)
	for _, other := range []Agreement{
		{17, 3, 4, 3, 10}, {17, 3, 4, 4, 11}, {17, 5, 4, 4, 10}, {17, 4, 3, 4, 10},
	} {
		_, err = s.Settle(ctx, other)
		require.ErrorIs(t, err, ErrConflict)
	}
	for _, bad := range []Agreement{
		{0, 3, 4, 4, 10}, {17, 3, 3, 3, 10}, {17, 3, 4, 5, 10}, {17, 3, 4, 4, -1}, {17, 0, 4, 4, 10},
	} {
		_, err = s.Settle(ctx, bad)
		require.ErrorIs(t, err, ErrInvalid)
	}
	require.Equal(t, got, repo.row)
}
