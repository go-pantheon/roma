package life

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSecondTickTailRunsAfterRegularCallbacks(t *testing.T) {
	t.Parallel()

	tf := newBuiltinEventFuncs()
	var order []string
	// Register tail before regular ticks to ensure ordering is independent of assembly order.
	tf.RegisterSecondTickTail(func(Context) error {
		order = append(order, "tail-1")
		return nil
	})
	tf.RegisterSecondTick(func(Context) error {
		order = append(order, "regular-1")
		return nil
	})
	tf.RegisterSecondTick(func(Context) error {
		order = append(order, "regular-2")
		return nil
	})
	tf.RegisterSecondTickTail(func(Context) error {
		order = append(order, "tail-2")
		return nil
	})

	require.NoError(t, tf.secondTick(nil))
	require.Equal(t, []string{"regular-1", "regular-2", "tail-1", "tail-2"}, order)
}

func TestSecondTickTailSkippedWhenRegularFails(t *testing.T) {
	t.Parallel()

	tf := newBuiltinEventFuncs()
	boom := errors.New("recovery failed")
	tailCalled := false

	tf.RegisterSecondTick(func(Context) error {
		return boom
	})
	tf.RegisterSecondTickTail(func(Context) error {
		tailCalled = true
		return nil
	})

	err := tf.secondTick(nil)
	require.ErrorIs(t, err, boom)
	require.False(t, tailCalled)
}
