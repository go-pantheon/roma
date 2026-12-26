//go:build integration

package placement

import (
	"context"
	"crypto/rand"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/stretchr/testify/require"
	client "go.etcd.io/etcd/client/v3"
)

func TestClaimAndHandoff(t *testing.T) {
	t.Parallel()
	endpoint := os.Getenv("ROMA_ROOM_ETCD_ADDR")
	require.NotEmpty(t, endpoint)
	c, err := client.New(client.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()

	label := &conf.Label{Profile: rand.Text(), Service: "room", Color: "test"}
	first, release, err := Start(c, label)
	require.NoError(t, err)
	defer release()
	shard := Shard{0, 2}
	require.True(t, shard.Prefers(42))
	other, stop, err := Start(c, label)
	require.NoError(t, err)
	defer stop()
	require.NotEqual(t, first.BootID(), other.BootID())
	md := map[string]string{}
	shard.Advertise(md, other)
	require.Equal(t, map[string]string{"pantheon.boot": other.BootID(), "pantheon.shard": "0", "pantheon.shards": "2"}, md)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	alive, err := other.Alive(ctx, first.BootID())
	require.NoError(t, err)
	require.True(t, alive)
	release()
	alive, err = other.Alive(ctx, first.BootID())
	require.NoError(t, err)
	require.False(t, alive)
	next, cleanup, err := Start(c, label)
	require.NoError(t, err)
	defer cleanup()
	require.NotEqual(t, first.BootID(), next.BootID())
	release()
	alive, err = other.Alive(ctx, next.BootID())
	require.NoError(t, err)
	require.True(t, alive, "stale cleanup must never release the new generation")
}
