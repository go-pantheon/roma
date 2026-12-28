package space

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestCheckpointSaveErrorReportedOnce(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{
		"canceled": context.Canceled,
		"busy":     actor.ErrBusy,
		"stopped":  actor.ErrStopped,
		"unknown":  ownership.ErrUnknown,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkCheckpointSaveError(t, cause)
		})
		t.Run("wrapped_"+name, func(t *testing.T) {
			t.Parallel()
			checkCheckpointSaveError(t, fmt.Errorf("checkpoint save: %w", cause))
		})
	}
}

func checkCheckpointSaveError(t *testing.T, injected error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const id = 42
		request, cancel := context.WithCancel(t.Context())
		defer cancel()
		var writes atomic.Int32
		store := &checkpointStore{write: func(ctx context.Context) error {
			writes.Add(1)
			cancel()
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 2*time.Second || ctx.Err() != nil {
				t.Errorf("checkpoint save budget = %v, error = %v", time.Until(deadline), ctx.Err())
			}
			return injected
		}}
		store.value = New(id, 1, 1, 1)
		var reports []error
		r := NewRuntime(store, func(room int64, err error) {
			if room != id {
				t.Errorf("reported room = %d, want %d", room, id)
			}
			reports = append(reports, err)
		})
		a := mustBind(t, r, id)
		_, err := r.Execute(request, a, Command{ID: id, Actor: 2, Action: Request}, 2)
		require.NoError(t, err)
		require.Zero(t, writes.Load())

		time.Sleep(checkpointDelay)
		synctest.Wait()
		require.Equal(t, int32(1), writes.Load())
		require.Len(t, reports, 1)
		require.Same(t, injected, reports[0])
		require.False(t, r.Valid(a))

		// Cross the busy retry interval before Stop reports the pinned activation.
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, reports, 1)
		require.ErrorIs(t, r.Stop(t.Context()), ownership.ErrUnknown)
		require.Equal(t, int32(1), writes.Load())
	})
}
