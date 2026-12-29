package workshop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSessionsJoinAfterFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	failed := errors.New("heartbeat rejected")
	started := make(chan struct{})
	var stopped atomic.Bool
	err := runSessions(ctx, []int64{1, 2}, func() time.Duration { return 0 }, func(ctx context.Context, id int64) error {
		if id == 1 {
			close(started)
			<-ctx.Done()
			stopped.Store(true)
			return ctx.Err()
		}
		select {
		case <-started:
			return failed
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	require.ErrorIs(t, err, failed)
	require.True(t, stopped.Load())
}

func TestSessionsCompleteAndCancel(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	work := func(context.Context, int64) error { runs.Add(1); return nil }
	delay := func() time.Duration { return 0 }
	ids := []int64{17, 18}
	require.NoError(t, runSessions(t.Context(), ids, delay, work))
	require.EqualValues(t, 2, runs.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, runSessions(ctx, ids, delay, work), context.Canceled)
	require.EqualValues(t, 2, runs.Load())
}

func TestFailureInterruptsLoginDelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	failed := errors.New("login failed")
	err := runSessions(ctx, []int64{17, 18}, func() time.Duration { return time.Hour }, func(context.Context, int64) error { return failed })
	require.ErrorIs(t, err, failed)
}
