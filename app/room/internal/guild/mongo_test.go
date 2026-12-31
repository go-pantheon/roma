package guild

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/description"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

const (
	testGuildUUIDHex = "0123456789abcdef0123456789abcdef"
	testGuildSecret  = "super-secret-guild-pass-987654"
	testGuildSource  = "pantheon_guild:" + testGuildSecret +
		"@mongo-0:27017,mongo-1:27017,mongo-2:27017/pantheon_guild" +
		"?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false"
)

func testGuildUUIDBytes() [16]byte {
	return [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}
}

type trackingMockDeployment struct {
	*drivertest.MockDeployment

	mu            sync.Mutex
	events        []string
	disconnects   atomic.Int32
	bounded       atomic.Bool
	disconnectErr error
	onStart       func(e *event.CommandStartedEvent)
}

func newTrackingMockDeployment(replies ...bson.D) *trackingMockDeployment {
	return &trackingMockDeployment{
		MockDeployment: drivertest.NewMockDeployment(replies...),
	}
}

func (d *trackingMockDeployment) record(name string) {
	d.mu.Lock()
	d.events = append(d.events, name)
	d.mu.Unlock()
}

func (d *trackingMockDeployment) snapshotEvents() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.events))
	copy(out, d.events)
	return out
}

func (d *trackingMockDeployment) SelectServer(ctx context.Context, sel description.ServerSelector) (driver.Server, error) {
	if d.disconnects.Load() > 0 {
		return nil, mongo.ErrClientDisconnected
	}
	return d.MockDeployment.SelectServer(ctx, sel)
}

func (d *trackingMockDeployment) Disconnect(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= disconnectTimeout+time.Second {
		d.bounded.Store(true)
	}
	d.disconnects.Add(1)
	d.record("disconnect")
	if d.disconnectErr != nil {
		return d.disconnectErr
	}
	return d.MockDeployment.Disconnect(ctx)
}

func guildCursor(namespace string, records ...any) bson.D {
	return bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.M{
		"id": int64(0), "ns": DatabaseName + "." + namespace, "firstBatch": append(bson.A{}, records...),
	}}}
}

func guildCollectionsReply(uuid [16]byte, extra ...bson.M) bson.D {
	recs := make([]any, 0, 1+len(extra))
	recs = append(recs, bson.M{
		"name":    CollectionName,
		"type":    "collection",
		"options": bson.D{},
		"info": bson.M{
			"readOnly": false,
			"uuid":     bson.Binary{Subtype: 4, Data: uuid[:]},
		},
	})
	for _, e := range extra {
		recs = append(recs, e)
	}
	return guildCursor("$cmd.listCollections", recs...)
}

func guildIndexesReply(extra ...bson.D) bson.D {
	idIdx := bson.D{
		{Key: "v", Value: int32(2)},
		{Key: "key", Value: bson.D{{Key: "_id", Value: int32(1)}}},
		{Key: "name", Value: "_id_"},
	}
	recs := make([]any, 0, 1+len(extra))
	recs = append(recs, idIdx)
	for _, e := range extra {
		recs = append(recs, e)
	}
	return guildCursor(CollectionName, recs...)
}

func guildAuthReply(user, authDB string, privileges bson.A) bson.D {
	return bson.D{{Key: "ok", Value: 1}, {Key: "authInfo", Value: bson.M{
		"authenticatedUsers":          bson.A{bson.M{"user": user, "db": authDB}},
		"authenticatedUserPrivileges": privileges,
	}}}
}

func exactGuildPrivileges() bson.A {
	return bson.A{
		bson.M{
			"resource": bson.M{"db": DatabaseName, "collection": ""},
			"actions":  bson.A{"listCollections"},
		},
		bson.M{
			"resource": bson.M{"db": DatabaseName, "collection": CollectionName},
			"actions":  bson.A{"find", "insert", "update", "listIndexes"},
		},
	}
}

func mockClientWithReplies(t *testing.T, dbName string, commands *[]string, replies ...bson.D) *mongo.Database {
	t.Helper()
	opts := options.Client().SetRetryWrites(false).SetRetryReads(false).SetMonitor(&event.CommandMonitor{
		Started: func(_ context.Context, e *event.CommandStartedEvent) {
			*commands = append(*commands, e.CommandName)
		},
	})
	require.NoError(t, xoptions.SetInternalClientOptions(opts, "deployment", drivertest.NewMockDeployment(replies...)))
	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	t.Cleanup(func() { disconnectClient(client) })
	return client.Database(dbName)
}

func attachTrackingDeployment(dep *trackingMockDeployment) func(*options.ClientOptions) error {
	return func(opts *options.ClientOptions) error {
		// Clear credentials after URI validation so drivertest mock executes commands
		// directly without SCRAM handshake while preserving all validated client options.
		opts.Auth = nil
		opts.SetMonitor(&event.CommandMonitor{
			Started: func(_ context.Context, e *event.CommandStartedEvent) {
				if e.CommandName != "endSessions" {
					dep.record(e.CommandName)
				}
				if dep.onStart != nil {
					dep.onStart(e)
				}
			},
		})
		return xoptions.SetInternalClientOptions(opts, "deployment", dep)
	}
}

func TestGuildClientOptionsValidation(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		testGuildSource,
		"pantheon_guild:" + testGuildSecret +
			"@mongo-0:27017/pantheon_guild" +
			"?retryWrites=false&w=majority&readConcernLevel=majority&readPreference=primary&replicaSet=rs0&authSource=admin",
		"pantheon_guild:p%40ss@mongo-0:27017/pantheon_guild" +
			"?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
	} {
		opts, err := guildClientOptions(valid)
		require.NoError(t, err, "valid=%q", valid)
		require.NotNil(t, opts.ReadPreference)
		require.Equal(t, readpref.PrimaryMode, opts.ReadPreference.Mode())
		require.NotNil(t, opts.RetryReads)
		require.False(t, *opts.RetryReads)
		require.NotNil(t, opts.RetryWrites)
		require.False(t, *opts.RetryWrites)
		require.NotNil(t, opts.Auth)
		require.Equal(t, RuntimeUser, opts.Auth.Username)
		require.Equal(t, AuthSource, opts.Auth.AuthSource)
		require.NotNil(t, opts.ReplicaSet)
		require.Equal(t, ReplicaSet, *opts.ReplicaSet)
		require.NotNil(t, opts.ReadConcern)
		require.Equal(t, "majority", opts.ReadConcern.Level)
		require.NotNil(t, opts.WriteConcern)
		require.Equal(t, "majority", opts.WriteConcern.W)
	}

	const base = "pantheon_guild:" + testGuildSecret + "@mongo-0:27017/pantheon_guild"
	invalidCases := []string{
		"",
		" " + testGuildSource,
		testGuildSource + " ",
		"mongodb://" + testGuildSource,
		"mongodb+srv://" + testGuildSource,
		"MONGODB://" + testGuildSource,
		"//" + testGuildSource,
		testGuildSource + "#frag",
		"pantheon:" + testGuildSecret + "@mongo-0:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"pantheon_init:" + testGuildSecret + "@mongo-0:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"%70antheon_guild:" + testGuildSecret + "@mongo-0:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"pantheon_guild:@mongo-0:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"pantheon_guild:" + testGuildSecret + "@mongo-0:27017/pantheon?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"pantheon_guild:" + testGuildSecret + "@mongo-0:27017/pantheon_guild/?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		"pantheon_guild:" + testGuildSecret + "@mongo-0:27017/%70antheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		// Missing each of the 6 required options.
		base + "?replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority",
		// Wrong values for required options.
		base + "?authSource=pantheon_guild&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs1&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=secondary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primaryPreferred&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=Primary&readConcernLevel=majority&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=local&w=majority&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=1&retryWrites=false",
		base + "?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=true",
		// Extra options strictly rejected (no unapproved options permitted).
		testGuildSource + "&directConnection=true",
		testGuildSource + "&directConnection=false",
		testGuildSource + "&retryReads=true",
		testGuildSource + "&retryReads=false",
		testGuildSource + "&appName=room",
		testGuildSource + "&tls=true",
		testGuildSource + "&maxPoolSize=10",
		testGuildSource + "&wTimeoutMS=5000",
		testGuildSource + "&journal=true",
		testGuildSource + "&journal=false",
		testGuildSource + "&readPreferenceTags=dc:ny",
		testGuildSource + "&maxStalenessSeconds=90",
		testGuildSource + "&loadBalanced=true",
		testGuildSource + "&unknownOption=1",
		// Ambiguous, duplicate, or malformed query parameters.
		testGuildSource + "&w=majority",
		testGuildSource + "&W=1",
		testGuildSource + "&retrywrites=true",
		testGuildSource + "&authsource=other",
		testGuildSource + "&%77=majority",
		testGuildSource + "&",
		testGuildSource + "&&readPreference=primary",
		testGuildSource + ";readPreference=secondary",
		testGuildSource + "&flagonly",
		testGuildSource + "&readPreference=",
	}
	for _, bad := range invalidCases {
		_, err := guildClientOptions(bad)
		require.Error(t, err, "bad=%q", bad)
		require.NotContains(t, err.Error(), testGuildSecret)
		require.NotContains(t, err.Error(), "mongo-0")
	}
}

func TestGuildPrivilegeVerification(t *testing.T) {
	t.Parallel()

	check := func(reply bson.D) bool {
		var cmds []string
		db := mockClientWithReplies(t, AuthSource, &cmds, reply)
		ok := authorizedGuild(t.Context(), db.Client())
		require.Equal(t, []string{"connectionStatus"}, cmds)
		return ok
	}

	// Exact 5 privileges pass (regardless of action ordering).
	require.True(t, check(guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges())))
	require.True(t, check(guildAuthReply(RuntimeUser, AuthSource, bson.A{
		bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"update", "listIndexes", "insert", "find"}},
		bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
	})))

	// Counterexamples: identity, under-granted, over-granted, DDL, cross-DB, cluster, duplicates.
	counterexamples := []struct {
		name  string
		reply bson.D
	}{
		{"wrong_user_pantheon", guildAuthReply("pantheon", AuthSource, exactGuildPrivileges())},
		{"wrong_auth_db", guildAuthReply(RuntimeUser, DatabaseName, exactGuildPrivileges())},
		{"no_authenticated_user", bson.D{{Key: "ok", Value: 1}, {Key: "authInfo", Value: bson.M{
			"authenticatedUsers":          bson.A{},
			"authenticatedUserPrivileges": exactGuildPrivileges(),
		}}}},
		{"two_authenticated_users", bson.D{{Key: "ok", Value: 1}, {Key: "authInfo", Value: bson.M{
			"authenticatedUsers": bson.A{
				bson.M{"user": RuntimeUser, "db": AuthSource},
				bson.M{"user": "pantheon", "db": AuthSource},
			},
			"authenticatedUserPrivileges": exactGuildPrivileges(),
		}}}},
		{"missing_listCollections", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes"}},
		})},
		{"missing_update", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "listIndexes"}},
		})},
		{"missing_listIndexes", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update"}},
		})},
		{"extra_ddl_createCollection", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections", "createCollection"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes"}},
		})},
		{"extra_ddl_createIndex", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes", "createIndex"}},
		})},
		{"extra_ddl_dropCollection", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes", "dropCollection"}},
		})},
		{"extra_remove_action", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes", "remove"}},
		})},
		{"extra_cluster_replSetGetStatus", guildAuthReply(RuntimeUser, AuthSource, append(
			exactGuildPrivileges(),
			bson.M{"resource": bson.M{"cluster": true}, "actions": bson.A{"replSetGetStatus"}},
		))},
		{"cross_db_pantheon_spaces", guildAuthReply(RuntimeUser, AuthSource, append(
			exactGuildPrivileges(),
			bson.M{"resource": bson.M{"db": PrimaryDatabaseName, "collection": "spaces"}, "actions": bson.A{"find"}},
		))},
		{"extra_collection_same_db", guildAuthReply(RuntimeUser, AuthSource, append(
			exactGuildPrivileges(),
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": "other"}, "actions": bson.A{"find"}},
		))},
		{"wildcard_all_dbs", guildAuthReply(RuntimeUser, AuthSource, bson.A{
			bson.M{"resource": bson.M{"db": "", "collection": ""}, "actions": bson.A{"listCollections"}},
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes"}},
		})},
		{"duplicate_collection_privilege", guildAuthReply(RuntimeUser, AuthSource, append(
			exactGuildPrivileges(),
			bson.M{"resource": bson.M{"db": DatabaseName, "collection": CollectionName}, "actions": bson.A{"find", "insert", "update", "listIndexes"}},
		))},
		{"server_error_reply", bson.D{{Key: "ok", Value: 0}, {Key: "errmsg", Value: "private-auth-error"}}},
	}

	for _, tc := range counterexamples {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.False(t, check(tc.reply))
		})
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestProductionDisabledAndPrimaryDBGuards(t *testing.T) {
	t.Run("disabled ignores guild mongo env and never connects", func(t *testing.T) {
		t.Setenv(EnvEnabled, "0")
		require.NoError(t, os.Unsetenv(EnvEnabled))
		t.Setenv(EnvMongoSource, "mongodb://bad-source-never-read")
		t.Setenv(EnvCollectionUUID, "not-a-uuid")
		rt, cleanup, err := NewProduction(nil, nil)
		require.NoError(t, err)
		require.Nil(t, rt)
		require.NotNil(t, cleanup)
		cleanup()
	})

	t.Run("rejects primary db not named pantheon without touching it", func(t *testing.T) {
		t.Setenv(EnvEnabled, "1")
		t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
		t.Setenv(EnvMongoSource, testGuildSource)
		var primaryCmds []string
		wrongDB := mockClientWithReplies(t, "other_db", &primaryCmds)
		rt, cleanup, err := NewProduction(wrongDB, newFakeNode("boot-wrongdb"))
		require.Error(t, err)
		require.Nil(t, rt)
		require.Nil(t, cleanup)
		require.Empty(t, primaryCmds)
	})

	t.Run("missing guild mongo source rejected without touching primary db", func(t *testing.T) {
		t.Setenv(EnvEnabled, "1")
		t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
		t.Setenv(EnvMongoSource, testGuildSource)
		require.NoError(t, os.Unsetenv(EnvMongoSource))
		var primaryCmds []string
		primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
		rt, cleanup, err := NewProduction(primaryDB, newFakeNode("boot-missing-src"))
		require.Error(t, err)
		require.Nil(t, rt)
		require.Nil(t, cleanup)
		require.Empty(t, primaryCmds)
	})
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestProductionSingleClientLifecycleAndDrain(t *testing.T) {
	uuid := testGuildUUIDBytes()
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	var primaryCmds []string
	primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
	node := newFakeNode("boot-prod")

	dep := newTrackingMockDeployment(
		guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
		guildCollectionsReply(uuid),
		guildIndexesReply(),
		guildCollectionsReply(uuid),
		guildCursor(CollectionName),                         // Acquire initial read -> ErrMissing
		bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}}, // Acquire insert v0
		bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}, // Save v1
		bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}, // Release on Drain
	)
	rt, cleanup, err := openProduction(primaryDB, node, attachTrackingDeployment(dep))
	require.NoError(t, err)
	require.NotNil(t, rt)
	require.NotNil(t, cleanup)
	require.Empty(t, primaryCmds, "primary pantheon client must never be used for guild")
	require.Equal(t, []string{"connectionStatus", "listCollections", "listIndexes", "listCollections"}, dep.snapshotEvents())
	require.Zero(t, dep.disconnects.Load())

	ctx := t.Context()
	b, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	raw, err := b.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)
	rep := decodeReplyForTest(t, raw)
	require.Equal(t, CodeOK, rep.code)
	require.Equal(t, int64(1), rep.snapshotV)
	require.Equal(t, RoleLeader, rep.role)

	raw, err = b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	require.Equal(t, int64(1), decodeReplyForTest(t, raw).snapshotV)
	b.Close()

	// Joint drain runs while dedicated client is still connected, then cleanup disconnects boundedly.
	require.NoError(t, rt.DrainResult())
	require.Zero(t, dep.disconnects.Load(), "dedicated client must remain connected through DrainResult")
	cleanup()
	require.Equal(t, int32(1), dep.disconnects.Load())
	require.True(t, dep.bounded.Load(), "disconnect must use a bounded timeout context")
	require.Equal(t, []string{
		"connectionStatus", "listCollections", "listIndexes", "listCollections",
		"find", "insert", "update", "update", "disconnect",
	}, dep.snapshotEvents())
	require.Empty(t, primaryCmds, "primary pantheon client must remain untouched through full guild lifecycle")

	// Second cleanup is idempotent and does not disconnect again.
	cleanup()
	require.Equal(t, int32(1), dep.disconnects.Load())
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestProductionColdRecoveryFromPersistedSnapshot(t *testing.T) {
	uuid := testGuildUUIDBytes()
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	var primaryCmds []string
	primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
	node := newFakeNode("boot-cold")

	digest := strings.Repeat("a", 64)
	persistedReleased := bson.M{
		"_id":        int64(72),
		"version":    int64(3),
		"closed":     false,
		"leader":     int64(17),
		"members":    bson.A{bson.M{"uid": int64(17), "sid": int64(1)}},
		"applicants": bson.A{bson.M{"uid": int64(18), "sid": int64(2)}, bson.M{"uid": int64(19), "sid": int64(3)}},
		"ownership": bson.M{
			"epoch":      int64(1),
			"boot":       "",
			"activation": "",
			"change":     "prev-rel",
			"commit":     "prev-commit",
			"digest":     digest,
		},
	}
	dep := newTrackingMockDeployment(
		guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
		guildCollectionsReply(uuid),
		guildIndexesReply(),
		guildCollectionsReply(uuid),
		guildCursor(CollectionName, persistedReleased), // cold find v3
	)
	dep.onStart = func(e *event.CommandStartedEvent) {
		if e.CommandName != "findAndModify" {
			return
		}
		act := e.Command.Lookup("update", "$set", "ownership.activation").StringValue()
		acquiredEpoch2 := bson.M{
			"_id":        int64(72),
			"version":    int64(3),
			"closed":     false,
			"leader":     int64(17),
			"members":    bson.A{bson.M{"uid": int64(17), "sid": int64(1)}},
			"applicants": bson.A{bson.M{"uid": int64(18), "sid": int64(2)}, bson.M{"uid": int64(19), "sid": int64(3)}},
			"ownership": bson.M{
				"epoch":      int64(2),
				"boot":       "boot-cold",
				"activation": act,
				"change":     act,
				"commit":     "prev-commit",
				"digest":     digest,
			},
		}
		dep.AddResponses(
			bson.D{{Key: "ok", Value: 1}, {Key: "value", Value: acquiredEpoch2}},              // findAndModify acquire epoch 2
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}, // Save approve v4
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}, // Release v4 on cleanup
		)
	}
	rt, cleanup, err := openProduction(primaryDB, node, attachTrackingDeployment(dep))
	require.NoError(t, err)

	ctx := t.Context()
	b, err := rt.Bind(ctx, 72, 17, 1, false)
	require.NoError(t, err)
	require.Equal(t, int64(2), b.Token().Epoch)

	raw, err := b.Execute(ctx, SeqDetail, []byte{1})
	require.NoError(t, err)
	rep := decodeReplyForTest(t, raw)
	require.Equal(t, int64(3), rep.snapshotV)
	require.Equal(t, RoleLeader, rep.role)
	require.Equal(t, []Participant{{UID: 17, SID: 1}}, rep.members)
	require.Equal(t, []Participant{{UID: 18, SID: 2}, {UID: 19, SID: 3}}, rep.applicants)

	raw, err = b.Execute(ctx, SeqApprove, approvePayload(18))
	require.NoError(t, err)
	rep = decodeReplyForTest(t, raw)
	require.Equal(t, int64(4), rep.snapshotV)
	require.Equal(t, []Participant{{UID: 17, SID: 1}, {UID: 18, SID: 2}}, rep.members)
	require.Equal(t, []Participant{{UID: 19, SID: 3}}, rep.applicants)
	b.Close()

	// Direct cleanup drains before bounded disconnect.
	cleanup()
	require.NoError(t, rt.DrainResult())
	require.Equal(t, int32(1), dep.disconnects.Load())
	require.True(t, dep.bounded.Load())
	require.Equal(t, []string{
		"connectionStatus", "listCollections", "listIndexes", "listCollections",
		"find", "findAndModify", "update", "update", "disconnect",
	}, dep.snapshotEvents())
	require.Empty(t, primaryCmds)
}

//nolint:paralleltest // mutates process environment via t.Setenv and default slog logger.
func TestProductionStartupFailuresDisconnectSafely(t *testing.T) {
	uuid := testGuildUUIDBytes()
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	defer slog.SetDefault(prev)

	var primaryCmds []string
	primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
	node := newFakeNode("boot-fail")
	otherUUID := [16]byte{0xff}
	extraColl := bson.M{
		"name":    "extra",
		"type":    "collection",
		"options": bson.D{},
		"info":    bson.M{"readOnly": false, "uuid": bson.Binary{Subtype: 4, Data: otherUUID[:]}},
	}

	cases := []struct {
		name          string
		replies       []bson.D
		disconnectErr error
	}{
		{
			name: "privilege_rejected",
			replies: []bson.D{
				guildAuthReply(RuntimeUser, AuthSource, append(
					exactGuildPrivileges(),
					bson.M{"resource": bson.M{"cluster": true}, "actions": bson.A{"replSetGetStatus"}},
				)),
			},
		},
		{
			name: "auth_server_error_with_disconnect_error",
			replies: []bson.D{
				{{Key: "ok", Value: 0}, {Key: "errmsg", Value: "private-server-secret-detail"}},
			},
			disconnectErr: errors.New("raw-disconnect-secret-detail"),
		},
		{
			name: "uuid_mismatch",
			replies: []bson.D{
				guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
				guildCollectionsReply(otherUUID),
			},
		},
		{
			name: "missing_guilds_collection",
			replies: []bson.D{
				guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
				{
					{Key: "ok", Value: 1},
					{Key: "cursor", Value: bson.D{
						{Key: "id", Value: int64(0)},
						{Key: "ns", Value: DatabaseName + ".$cmd.listCollections"},
						{Key: "firstBatch", Value: bson.A{extraColl}},
					}},
				},
			},
		},
		{
			name: "missing_id_index",
			replies: []bson.D{
				guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
				guildCollectionsReply(uuid),
				{
					{Key: "ok", Value: 1},
					{Key: "cursor", Value: bson.D{
						{Key: "id", Value: int64(0)},
						{Key: "ns", Value: DatabaseName + "." + CollectionName},
						{Key: "firstBatch", Value: bson.A{bson.D{
							{Key: "v", Value: int32(2)},
							{Key: "key", Value: bson.D{{Key: "leader", Value: int32(1)}}},
							{Key: "name", Value: "leader_1"},
						}}},
					}},
				},
			},
		},
		{
			name: "toctou_uuid_changed",
			replies: []bson.D{
				guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
				guildCollectionsReply(uuid),
				guildIndexesReply(),
				guildCollectionsReply(otherUUID),
			},
		},
	}

	for _, tc := range cases {
		dep := newTrackingMockDeployment(tc.replies...)
		dep.disconnectErr = tc.disconnectErr
		rt, cleanup, err := openProduction(primaryDB, node, attachTrackingDeployment(dep))
		require.Error(t, err, tc.name)
		require.Nil(t, rt, tc.name)
		require.Nil(t, cleanup, tc.name)
		require.Equal(t, int32(1), dep.disconnects.Load(), tc.name)
		require.True(t, dep.bounded.Load(), tc.name)
		require.NotContains(t, err.Error(), testGuildSecret, tc.name)
		require.NotContains(t, err.Error(), "mongo-0", tc.name)
		require.NotContains(t, err.Error(), "private-server-secret-detail", tc.name)
		require.NotContains(t, err.Error(), "raw-disconnect-secret-detail", tc.name)
	}
	require.Empty(t, primaryCmds)
	logged := logBuf.String()
	require.Contains(t, logged, "guild MongoDB disconnect failed")
	require.NotContains(t, logged, testGuildSecret)
	require.NotContains(t, logged, "mongo-0")
	require.NotContains(t, logged, "private-server-secret-detail")
	require.NotContains(t, logged, "raw-disconnect-secret-detail")
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestProductionPrimaryDatabaseMatchesMultiSIDTarget(t *testing.T) {
	uuid := testGuildUUIDBytes()
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	node := newFakeNode("boot-multi-sid")
	startupReplies := func() []bson.D {
		return []bson.D{
			guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
			guildCollectionsReply(uuid),
			guildIndexesReply(),
			guildCollectionsReply(uuid),
		}
	}

	// Invalid PANTHEON_MULTI_SID fails fast even when guild is disabled.
	t.Setenv(startup.EnvMultiSID, "0")
	t.Setenv(EnvEnabled, "0")
	rt, cleanup, err := openProduction(mockClientWithReplies(t, PrimaryDatabaseName, new([]string)), node, nil)
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	require.Nil(t, rt)
	require.Nil(t, cleanup)

	// Multi-SID SID=7 accepts primary pantheon_s7 and shares pantheon_guild.guilds.
	t.Setenv(EnvEnabled, "1")
	t.Setenv(startup.EnvMultiSID, "1")
	t.Setenv(startup.EnvServerID, "7")

	var primaryS7Cmds []string
	primaryS7 := mockClientWithReplies(t, "pantheon_s7", &primaryS7Cmds)
	dep := newTrackingMockDeployment(startupReplies()...)
	rt, cleanup, err = openProduction(primaryS7, node, attachTrackingDeployment(dep))
	require.NoError(t, err)
	require.NotNil(t, rt)
	cleanup()
	require.NoError(t, rt.DrainResult())
	require.Empty(t, primaryS7Cmds)

	// Multi-SID SID=7 rejects pantheon and pantheon_s2 primary DBs.
	for _, wrongDB := range []string{PrimaryDatabaseName, "pantheon_s2"} {
		rt, cleanup, err = openProduction(mockClientWithReplies(t, wrongDB, new([]string)), node, nil)
		require.ErrorContains(t, err, "expected primary Mongo database")
		require.Nil(t, rt)
		require.Nil(t, cleanup)
	}

	// Multi-SID SID=1 requires pantheon and rejects pantheon_s7.
	t.Setenv(startup.EnvServerID, "1")
	rt, cleanup, err = openProduction(mockClientWithReplies(t, "pantheon_s7", new([]string)), node, nil)
	require.ErrorContains(t, err, "expected primary Mongo database")
	require.Nil(t, rt)
	require.Nil(t, cleanup)

	// Single-server mode with explicit SID=7 still requires pantheon and rejects pantheon_s7.
	require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
	t.Setenv(startup.EnvServerID, "7")
	rt, cleanup, err = openProduction(mockClientWithReplies(t, "pantheon_s7", new([]string)), node, nil)
	require.ErrorContains(t, err, "expected primary Mongo database")
	require.Nil(t, rt)
	require.Nil(t, cleanup)

	depSingle7 := newTrackingMockDeployment(startupReplies()...)
	rt, cleanup, err = openProduction(mockClientWithReplies(t, PrimaryDatabaseName, new([]string)), node, attachTrackingDeployment(depSingle7))
	require.NoError(t, err)
	require.NotNil(t, rt)
	cleanup()
	require.NoError(t, rt.DrainResult())
}
