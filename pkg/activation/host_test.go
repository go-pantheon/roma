package activation

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestReadGateBoundsAndRelease(t *testing.T) {
	t.Parallel()
	var g ReadGate
	require.True(t, g.Admit(2))
	require.True(t, g.Admit(2))
	require.False(t, g.Admit(2))
	g.Release()
	require.True(t, g.Admit(2))
}

func TestHostIdleUnloadUnknownPinAndStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var released atomic.Int32
		h := New(Config{
			Scope:        "test",
			Kind:         "entity",
			MaxActive:    4,
			ActorDepth:   4,
			ColdLimit:    2,
			WriteTimeout: time.Second,
			StopTimeout:  2 * time.Second,
			IdleDelay:    5 * time.Second,
		}, Hooks[string]{
			Validate: func(*Slot[string]) bool { return true },
			Release: func(context.Context, *Slot[string]) error {
				released.Add(1)
				return nil
			},
		})

		slot, ok := h.ReserveSlot(1)
		require.True(t, ok)
		slot.State = "hello"
		slot.Published.Store(true)
		h.Attach(slot)
		require.True(t, h.Valid(slot))
		require.Equal(t, int32(3), h.MaxReaders())

		// Unbind triggers idle unload after IdleDelay.
		h.Unbind(slot)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(1), released.Load())
		require.Nil(t, h.Lookup(1))

		// Unknown error keeps slot pinned so it cannot be blindly re-acquired.
		slot2, ok := h.ReserveSlot(2)
		require.True(t, ok)
		slot2.Published.Store(true)
		err := h.Retire(slot2, ownership.ErrUnknown)
		require.True(t, errors.Is(err, ownership.ErrUnknown))
		require.NotNil(t, h.Lookup(2))
		require.False(t, h.Valid(slot2))

		// Fenced error evicts slot.
		slot3, ok := h.ReserveSlot(3)
		require.True(t, ok)
		slot3.Published.Store(true)
		require.ErrorIs(t, h.Retire(slot3, ownership.ErrFenced), ownership.ErrFenced)
		require.Nil(t, h.Lookup(3))

		// Stop returns ErrUnknown for pinned slot 2.
		require.ErrorIs(t, h.Stop(t.Context()), ownership.ErrUnknown)
	})
}
