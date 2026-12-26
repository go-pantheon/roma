package gate_test

import (
	"context"
	"os"
	"testing"

	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
)

func TestCapacityRoma(t *testing.T) {
	t.Parallel()
	require.Equal(t, "memory", os.Getenv("PAIR_MODE"))
	b := memoryBackend()
	node, directory := b.create("A")
	// Registered first to inspect the store after gRPC and runtime shutdown.
	t.Cleanup(func() {
		r, err := b.load(context.Background())
		require.NoError(t, err)
		require.Positive(t, r.CreatedAt)
		want := space.State{
			ID: 72, Kind: 4, Owner: 17, Version: 1, CreatedAt: r.CreatedAt,
			Members: []space.Member{{UID: 17, JoinedAt: r.CreatedAt}},
		}
		require.Equal(t, want, r.State)
		require.EqualValues(t, 1, r.T.Epoch)
		require.Empty(t, r.T.Boot)
		require.Empty(t, r.T.Activation)
	})
	signal(t, "ready", serve(t, node, directory))
	sampleUntilStop(t, "roma")
}
