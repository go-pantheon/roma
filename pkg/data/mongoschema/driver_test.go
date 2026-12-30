package mongoschema

import (
	"context"
	"errors"
	"testing"

	"github.com/go-pantheon/roma/pkg/startup"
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
	want := Identity{User: [16]byte{1}, Spaces: [16]byte{2}}
	pk := rawIndex(t, "_id_", "_id")
	user := cursor("user", pk, rawIndex(t, "id_1", "id", bson.E{Key: "unique", Value: true}), rawIndex(t, "sid_1", "sid"))
	spaces := cursor("spaces", pk)
	var read []string
	db := mockDB(t, &read, collections(1), user, spaces, collections(1))
	require.NoError(t, verify(t.Context(), db, want))
	require.Equal(t, []string{"listCollections", "listIndexes", "listIndexes", "listCollections"}, read)
	var changed []string
	db = mockDB(t, &changed, collections(1), user, spaces, collections(3))
	require.Error(t, verify(t.Context(), db, want))
	require.Equal(t, read, changed)
	var missing []string
	db = mockDB(t, &missing, cursor("$cmd.listCollections"))
	require.Error(t, verify(t.Context(), db, want))
	require.Equal(t, []string{"listCollections"}, missing)
	var replaced []string
	db = mockDB(t, &replaced, collections(3), user, spaces, collections(3))
	require.Error(t, verify(t.Context(), db, want))
	require.Equal(t, []string{"listCollections"}, replaced)
	var writes []string
	ok := bson.D{{Key: "ok", Value: 1}}
	db = mockDB(t, &writes, cursor("$cmd.listCollections"), ok, ok, collections(1), ok, user, spaces, collections(1))
	ids, err := initialize(t.Context(), db, func() error {
		writes = append(writes, "PG")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, want, ids)
	require.Equal(t, append([]string{"listCollections", "PG", "create", "create", "listCollections", "createIndexes"}, read[1:]...), writes)
	var swapped []string
	db = mockDB(t, &swapped, cursor("$cmd.listCollections"), ok, ok, collections(1), ok, user, spaces, collections(3))
	ids, err = initialize(t.Context(), db, func() error { return nil })
	require.Error(t, err)
	require.Zero(t, ids)
}

func TestInitializationStops(t *testing.T) {
	t.Parallel()
	var commands []string
	db := mockDB(t, &commands, collections(1))
	_, err := initialize(t.Context(), db, func() error {
		t.Fatal("SQL DDL before confirming fresh MongoDB")
		return nil
	})
	require.Error(t, err)
	require.Equal(t, []string{"listCollections"}, commands)
	var refused []string
	db = mockDB(t, &refused, cursor("$cmd.listCollections"))
	failure := errors.New("SQL precondition failed")
	_, err = initialize(t.Context(), db, func() error { return failure })
	require.ErrorIs(t, err, failure)
	require.Equal(t, []string{"listCollections"}, refused)
	var partial []string
	db = mockDB(t, &partial, cursor("$cmd.listCollections"), bson.D{{Key: "ok", Value: 1}},
		bson.D{{Key: "ok", Value: 0}, {Key: "errmsg", Value: "private server detail"}})
	_, err = initialize(t.Context(), db, func() error { return nil })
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

func TestExpectedFromDeployment(t *testing.T) {
	const user = "00112233445566778899aabbccddeeff"
	const spaces = "98000000000000000000000000000002"
	t.Setenv("PANTHEON_USER_UUID", user)
	t.Setenv("PANTHEON_SPACES_UUID", spaces)
	got, err := Expected()
	require.NoError(t, err)
	require.Equal(t, [16]byte{0, 17, 34, 51, 68, 85, 102, 119, 136, 153, 170, 187, 204, 221, 238, 255}, got.User)
	require.Equal(t, [16]byte{0x98, 15: 2}, got.Spaces)
	for _, invalid := range []string{"", "00000000000000000000000000000000", user[:30], user + "00",
		"00112233445566778899AABBCCDDEEFF", "00112233445566778899aabbccddeezz", "00112233-4455-6677-8899-aabbccddeeff", spaces} {
		t.Setenv("PANTHEON_USER_UUID", invalid)
		_, err = Expected()
		require.Error(t, err)
	}
	t.Setenv("PANTHEON_USER_UUID", user)
	t.Setenv("PANTHEON_SPACES_UUID", "")
	require.ErrorContains(t, Verify(t.Context(), "", ""), "identity declaration")
}

func TestMultiSIDEffectivePrivilegesAndSecondaryInit(t *testing.T) {
	t.Parallel()

	run := []string{"find", "insert", "update", "listIndexes"}
	initActions := []string{"find", "createCollection", "createIndex", "listIndexes"}

	check := func(user, expectedDB string, isInit bool, privileges bson.A) bool {
		reply := bson.D{{Key: "ok", Value: 1}, {Key: "authInfo", Value: bson.M{
			"authenticatedUsers":          bson.A{bson.M{"user": user, "db": "admin"}},
			"authenticatedUserPrivileges": privileges,
		}}}
		var commands []string
		db := mockDB(t, &commands, reply)
		ok := authorizedTarget(t.Context(), db.Client(), user, expectedDB, isInit)
		require.Equal(t, []string{"connectionStatus"}, commands)
		return ok
	}

	s7RuntimePrivs := bson.A{
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": ""}, "actions": bson.A{"listCollections"}},
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": "spaces"}, "actions": run},
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": "user"}, "actions": run},
		bson.M{"resource": bson.M{"cluster": true}, "actions": bson.A{"replSetGetStatus"}},
	}
	s7InitPrivs := bson.A{
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": ""}, "actions": bson.A{"listCollections"}},
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": "spaces"}, "actions": initActions},
		bson.M{"resource": bson.M{"db": "pantheon_s7", "collection": "user"}, "actions": initActions},
	}

	require.True(t, check("pantheon_s7", "pantheon_s7", false, s7RuntimePrivs))
	require.True(t, check("pantheon_s7_init", "pantheon_s7", true, s7InitPrivs))

	// Cross-DB privileges or extra database access must be rejected.
	require.False(t, check("pantheon_s7", "pantheon", false, s7RuntimePrivs))
	require.False(t, check("pantheon_s7", "pantheon_s7", true, s7RuntimePrivs))
	require.False(t, check("pantheon_s7_init", "pantheon_s7", false, s7InitPrivs))
	crossPrivs := append(bson.A{}, s7RuntimePrivs...)
	crossPrivs = append(crossPrivs, bson.M{"resource": bson.M{"db": "pantheon", "collection": "user"}, "actions": run})
	require.False(t, check("pantheon_s7", "pantheon_s7", false, crossPrivs))

	// Secondary Mongo-only initialization (prepare == nil) succeeds on an empty DB.
	want := Identity{User: [16]byte{1}, Spaces: [16]byte{2}}
	pk := rawIndex(t, "_id_", "_id")
	userIdx := cursor("user", pk, rawIndex(t, "id_1", "id", bson.E{Key: "unique", Value: true}), rawIndex(t, "sid_1", "sid"))
	spacesIdx := cursor("spaces", pk)
	ok := bson.D{{Key: "ok", Value: 1}}
	var cmds []string
	db := mockDB(t, &cmds, cursor("$cmd.listCollections"), ok, ok, collections(1), ok, userIdx, spacesIdx, collections(1))
	ids, err := initialize(t.Context(), db, nil)
	require.NoError(t, err)
	require.Equal(t, want, ids)
	require.Equal(t, []string{"listCollections", "create", "create", "listCollections", "createIndexes", "listIndexes", "listIndexes", "listCollections"}, cmds)

	// Non-empty DB is still rejected when prepare == nil.
	var nonEmpty []string
	db = mockDB(t, &nonEmpty, collections(1))
	_, err = initialize(t.Context(), db, nil)
	require.Error(t, err)
	require.Equal(t, []string{"listCollections"}, nonEmpty)

	// Identity.FormatEnvLines emits canonical 32-hex lines and rejects invalid identities.
	lines, err := want.FormatEnvLines()
	require.NoError(t, err)
	require.Equal(t,
		"PANTHEON_USER_UUID=01000000000000000000000000000000\n"+
			"PANTHEON_SPACES_UUID=02000000000000000000000000000000\n",
		lines,
	)
	_, err = (Identity{}).FormatEnvLines()
	require.Error(t, err)
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestVerifyAndInitRejectInvalidMultiSIDEnv(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "0")
	require.ErrorIs(t, Verify(t.Context(), "", ""), startup.ErrInvalidMultiSID)
	_, err := Init(t.Context(), "", "", nil)
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
}
