package mongoschema_test

import (
	"context"
	"testing"

	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

type pingCache struct{ redis.UniversalClient }

func (pingCache) Ping(context.Context) *redis.StatusCmd { return redis.NewStatusResult("PONG", nil) }

func snapshot(user, spaces byte) bson.D {
	spec := func(name string, n byte) bson.M {
		uuid := [16]byte{n}
		return bson.M{"name": name, "type": "collection", "options": bson.D{},
			"info": bson.M{"readOnly": false, "uuid": bson.Binary{Subtype: 4, Data: uuid[:]}}}
	}
	return bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.M{
		"id": int64(0), "ns": "pantheon.$cmd.listCollections",
		"firstBatch": bson.A{spec("spaces", spaces), spec("user", user)},
	}}}
}

func probeDB(t *testing.T, snapshots ...bson.D) *mongo.Database {
	t.Helper()
	opts := options.Client()
	require.NoError(t, xoptions.SetInternalClientOptions(opts, "deployment", drivertest.NewMockDeployment(snapshots...)))
	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Disconnect(context.Background())) })
	return client.Database("pantheon")
}

// Both services must reject replacement of either collection, even after a restart.
func TestDeclaredIdentities(t *testing.T) {
	t.Setenv("PANTHEON_USER_UUID", "01000000000000000000000000000000")
	t.Setenv("PANTHEON_SPACES_UUID", "02000000000000000000000000000000")
	original := snapshot(1, 2)
	for _, name := range []string{"user", "spaces"} {
		for _, replacement := range []bson.D{snapshot(1, 3), snapshot(3, 2)} {
			probe, err := admission.Dependencies(probeDB(t, original, original, replacement), name, pingCache{}, nil)
			require.NoError(t, err)
			require.NoError(t, probe(t.Context()))
			require.Error(t, probe(t.Context()))
			_, err = admission.Dependencies(probeDB(t, replacement), name, pingCache{}, nil)
			require.Error(t, err)
			_, err = admission.Dependencies(probeDB(t, original), name, pingCache{}, nil)
			require.NoError(t, err)
		}
	}
	t.Setenv("PANTHEON_USER_UUID", "")
	_, err := admission.Dependencies(probeDB(t, original), "spaces", pingCache{}, nil)
	require.Error(t, err)
}

type probeNode struct{ retired bool }

func (*probeNode) BootID() string                                { return "boot" }
func (n *probeNode) Valid() bool                                 { return !n.retired }
func (n *probeNode) Retire()                                     { n.retired = true }
func (n *probeNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

func TestRefreshRetiresOnConfirmedReplacement(t *testing.T) {
	t.Setenv("PANTHEON_USER_UUID", "01000000000000000000000000000000")
	t.Setenv("PANTHEON_SPACES_UUID", "02000000000000000000000000000000")
	original := snapshot(1, 2)
	failedRead := bson.D{{Key: "ok", Value: 0}, {Key: "errmsg", Value: "fixture interrupted"}}
	db := probeDB(t, original, failedRead, original, snapshot(3, 2), original)
	probe, err := admission.Dependencies(db, "spaces", pingCache{}, nil)
	require.NoError(t, err)
	node := new(probeNode)
	g := admission.New(node)
	g.Refresh(t.Context(), probe)
	require.Equal(t, "unavailable", g.Status().State)
	require.True(t, node.Valid())
	g.Refresh(t.Context(), probe)
	require.True(t, g.Ready())
	// Even an environment change cannot teach a running generation a replacement.
	t.Setenv("PANTHEON_USER_UUID", "03000000000000000000000000000000")
	g.Refresh(t.Context(), probe)
	require.False(t, node.Valid())
	require.Equal(t, "failed", g.Status().State)
	g.Refresh(t.Context(), probe)
	require.False(t, g.Ready())
}
