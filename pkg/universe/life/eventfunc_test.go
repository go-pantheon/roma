package life

import (
	"errors"
	"testing"

	"github.com/go-pantheon/roma/pkg/ownership"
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

func TestSecondTickTailRunsAndAggregatesErrorsWhenRegularFails(t *testing.T) {
	t.Parallel()

	tf := newBuiltinEventFuncs()
	regErr1 := errors.New("recovery failed")
	regErr2 := errors.New("status tick failed")
	tailErr := errors.New("delivery tick failed")
	var order []string

	tf.RegisterSecondTick(func(Context) error {
		order = append(order, "reg-1")
		return regErr1
	})
	tf.RegisterSecondTick(func(Context) error {
		order = append(order, "reg-2")
		return regErr2
	})
	tf.RegisterSecondTickTail(func(Context) error {
		order = append(order, "tail-1")
		return tailErr
	})
	tf.RegisterSecondTickTail(func(Context) error {
		order = append(order, "tail-2")
		return nil
	})

	err := tf.secondTick(nil)
	require.Equal(t, []string{"reg-1", "reg-2", "tail-1", "tail-2"}, order)
	require.ErrorIs(t, err, regErr1)
	require.ErrorIs(t, err, regErr2)
	require.ErrorIs(t, err, tailErr)
}

func TestSecondTickTailSkippedWhenRegularFenced(t *testing.T) {
	t.Parallel()

	tf := newBuiltinEventFuncs()
	regErr := errors.New("recovery failed")
	tailCalled := false

	tf.RegisterSecondTick(func(Context) error {
		return regErr
	})
	tf.RegisterSecondTick(func(Context) error {
		return ownership.ErrFenced
	})
	tf.RegisterSecondTickTail(func(Context) error {
		tailCalled = true
		return nil
	})

	err := tf.secondTick(nil)
	require.ErrorIs(t, err, regErr)
	require.ErrorIs(t, err, ownership.ErrFenced)
	require.False(t, tailCalled)
}
