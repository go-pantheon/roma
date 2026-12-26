package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStopOnRetirementDoesNotReplay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		valid := func() bool { return time.Since(start) < 2*time.Second }
		var attempts []time.Duration
		stopOnRetirement(ctx, valid, func() error {
			attempts = append(attempts, time.Since(start))
			time.Sleep(2 * time.Second)
			return context.DeadlineExceeded
		})
		require.Equal(t, []time.Duration{2 * time.Second}, attempts)
		require.NoError(t, ctx.Err())
	})
}

func TestStopOnRetirementCancelledBeforeTick(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		attempts := 0
		stopOnRetirement(ctx, func() bool { return false }, func() error {
			attempts++
			return errors.New("registry unavailable")
		})
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		require.Zero(t, attempts)
	})
}
