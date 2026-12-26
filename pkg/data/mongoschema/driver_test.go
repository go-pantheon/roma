package mongoschema

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

// Exercise the pinned driver's actual BSON encoding, cursor handling and
// command sequence without dialing a server or loading credentials.
func mockDB(t *testing.T, commands *[]string, replies ...bson.D) *mongo.Database {
	t.Helper()
	opts := options.Client().SetRetryWrites(false).SetRetryReads(false).SetMonitor(&event.CommandMonitor{
		Started: func(_ context.Context, e *event.CommandStartedEvent) {
			*commands = append(*commands, e.CommandName)
		},
	})
	require.NoError(t, xoptions.SetInternalClientOptions(opts, "deployment", drivertest.NewMockDeployment(replies...)))
	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	db := client.Database(databaseName)
	t.Cleanup(func() { disconnect(db) })
	return db
}

func cursor(namespace string, records ...any) bson.D {
	return bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.M{
		"id": int64(0), "ns": "pantheon." + namespace, "firstBatch": append(bson.A{}, records...),
	}}}
}

func collections(id byte) bson.D {
	spec := func(name string, n byte) bson.M {
		uuid := [16]byte{n}
		return bson.M{"name": name, "type": "collection", "options": bson.D{},
			"info": bson.M{"readOnly": false, "uuid": bson.Binary{Subtype: 4, Data: uuid[:]}}}
	}
	return cursor("$cmd.listCollections", spec("user", id), spec("spaces", 2))
}

func TestVerifyCommands(t *testing.T) {
	t.Parallel()
	pk := rawIndex(t, "_id_", "_id")
	user := cursor("user", pk, rawIndex(t, "id_1", "id", bson.E{Key: "unique", Value: true}), rawIndex(t, "sid_1", "sid"))
	spaces := cursor("spaces", pk)
	var read []string
	db := mockDB(t, &read, collections(1), user, spaces, collections(1))
	require.NoError(t, check(t.Context(), db))
	require.Equal(t, []string{"listCollections", "listIndexes", "listIndexes", "listCollections"}, read)
	var changed []string
	db = mockDB(t, &changed, collections(1), user, spaces, collections(3))
	require.Error(t, check(t.Context(), db))
	require.Equal(t, read, changed)
	var missing []string
	db = mockDB(t, &missing, cursor("$cmd.listCollections"))
	require.Error(t, check(t.Context(), db))
	require.Equal(t, []string{"listCollections"}, missing)
	var writes []string
	ok := bson.D{{Key: "ok", Value: 1}}
	db = mockDB(t, &writes, cursor("$cmd.listCollections"), ok, ok, ok, collections(1), user, spaces, collections(1))
	require.NoError(t, initialize(t.Context(), db, func() error {
		writes = append(writes, "PG")
		return nil
	}))
	require.Equal(t, append([]string{"listCollections", "PG", "create", "create", "createIndexes"}, read...), writes)
}

func TestInitializationStops(t *testing.T) {
	t.Parallel()
	var commands []string
	db := mockDB(t, &commands, collections(1))
	require.Error(t, initialize(t.Context(), db, func() error {
		t.Fatal("SQL DDL before confirming fresh MongoDB")
		return nil
	}))
	require.Equal(t, []string{"listCollections"}, commands)
	var refused []string
	db = mockDB(t, &refused, cursor("$cmd.listCollections"))
	failure := errors.New("SQL precondition failed")
	require.ErrorIs(t, initialize(t.Context(), db, func() error { return failure }), failure)
	require.Equal(t, []string{"listCollections"}, refused)
	var partial []string
	db = mockDB(t, &partial, cursor("$cmd.listCollections"), bson.D{{Key: "ok", Value: 1}},
		bson.D{{Key: "ok", Value: 0}, {Key: "errmsg", Value: "private server detail"}})
	err := initialize(t.Context(), db, func() error { return nil })
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.Equal(t, []string{"listCollections", "create", "create"}, partial)
}

func TestEffectivePrivileges(t *testing.T) {
	t.Parallel()
	allowed := func(user, source string, actions []string) bool {
		privileges := bson.A{
			bson.M{"resource": bson.M{"db": "pantheon", "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": "pantheon", "collection": "spaces"}, "actions": actions},
			bson.M{"resource": bson.M{"db": "pantheon", "collection": "user"}, "actions": actions},
		}
		if user == Runtime {
			privileges = append(privileges, bson.M{"resource": bson.M{"cluster": true}, "actions": bson.A{"replSetGetStatus"}})
		}
		reply := bson.D{{Key: "ok", Value: 1}, {Key: "authInfo", Value: bson.M{
			"authenticatedUsers":          bson.A{bson.M{"user": user, "db": source}},
			"authenticatedUserPrivileges": privileges,
		}}}
		var commands []string
		db := mockDB(t, &commands, reply)
		ok := authorized(t.Context(), db.Client(), user)
		require.Equal(t, []string{"connectionStatus"}, commands)
		return ok
	}
	run := []string{"find", "insert", "update", "listIndexes"}
	initActions := []string{"find", "createCollection", "createIndex", "listIndexes"}
	require.True(t, allowed(Runtime, "admin", run))
	require.True(t, allowed(Initializer, "admin", initActions))
	require.False(t, allowed(Runtime, "admin", initActions))
	require.False(t, allowed(Initializer, "admin", run))
	require.False(t, allowed(Runtime, "pantheon", run))
	require.False(t, allowed(Runtime, "admin", run[:3]))
	require.False(t, allowed(Runtime, "admin", []string{"find", "insert", "update", "listIndexes", "createIndex"}))
}
