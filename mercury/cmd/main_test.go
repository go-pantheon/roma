package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCommandReturnsWithoutSignal(t *testing.T) {
	t.Parallel()
	for _, want := range []error{nil, errors.New("heartbeat rejected"), context.Canceled} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		if errors.Is(want, context.Canceled) {
			cancel()
		}
		done := make(chan error, 1)
		go func() {
			done <- run(ctx, func(c context.Context) error {
				if c.Err() != nil {
					return c.Err()
				}
				return want
			})
		}()
		select {
		case got := <-done:
			cancel()
			require.ErrorIs(t, got, want)
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("command still waiting for signal")
		}
	}
}
