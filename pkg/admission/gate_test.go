package admission

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testNode struct{ lost atomic.Bool }

func (*testNode) BootID() string                                { return "boot" }
func (n *testNode) Valid() bool                                 { return !n.lost.Load() }
func (n *testNode) Retire()                                     { n.lost.Store(true) }
func (n *testNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

func TestEligibility(t *testing.T) {
	t.Parallel()
	for mask := 0; mask < 16; mask++ {
		n := new(testNode)
		g := New(n)
		require.Equal(t, "starting", g.Status().State)
		g.refresh(mask&1 != 0, time.Now())
		if mask&2 != 0 {
			g.refresh(true, time.Now().Add(-time.Minute))
		}
		if mask&4 != 0 {
			n.Retire()
		}
		if mask&8 != 0 {
			g.BeginDrain()
		}
		require.Equal(t, mask == 1, g.Ready(), mask)
		g.refresh(true, time.Now())
		require.Equal(t, mask&12 == 0, g.Ready(), mask)
	}
}

func TestDrainCannotReopen(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	g.refresh(true, time.Now())
	require.True(t, g.enter())
	g.BeginDrain()
	require.False(t, g.enter())
	require.Equal(t, Status{ID: "boot", State: "draining", Inflight: 1}, g.Status())
	g.BeginDrain()
	g.refresh(true, time.Now())
	g.leave()
	require.Equal(t, "drained", g.Status().State)
	require.False(t, g.Ready())
}

func TestDrainTimeoutSticky(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	g.refresh(true, time.Now())
	require.True(t, g.enter())
	g.BeginDrain()
	g.deadline = time.Now().Add(-time.Second)
	g.leave()
	g.BeginDrain()
	require.Equal(t, "failed", g.Status().State)
	require.Error(t, g.Err())
}
