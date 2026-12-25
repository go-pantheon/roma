//go:build integration

package placement

import (
	"context"
	"crypto/rand"
	"os"
	"testing"
	"time"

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
	prefix := "/pantheon/test/" + rand.Text()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := c.Delete(ctx, prefix+"/", client.WithPrefix())
		require.NoError(t, err)
	}()
	first, release, err := claim(c, prefix, "a", Shard{0, 2})
	require.NoError(t, err)
	require.True(t, first.Owns(42))
	_, _, err = claim(c, prefix, "b", Shard{0, 2})
	require.Error(t, err)
	_, _, err = claim(c, prefix, "b", Shard{1, 3})
	require.Error(t, err)
	_, other, err := claim(c, prefix, "b", Shard{1, 2})
	require.NoError(t, err)
	defer other()
	release()
	_, next, err := claim(c, prefix, "a", Shard{0, 2})
	require.NoError(t, err)
	defer next()
	release()
	_, _, err = claim(c, prefix, "c", Shard{0, 2})
	require.Error(t, err, "stale cleanup must never release the new generation")
}
