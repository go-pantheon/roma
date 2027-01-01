package guild

import (
	"context"
	"testing"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
)

func mustMarshalProto(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func mustUnmarshalGuildReply(t *testing.T, raw []byte) *climsg.SCGuildReply {
	t.Helper()
	var sc climsg.SCGuildReply
	require.NoError(t, proto.Unmarshal(raw, &sc))
	return &sc
}

func TestGuildV2LazyDualReadAndProtocolRoundTrip(t *testing.T) {
	t.Parallel()

	// 1. Legacy v1 BSON doc (no schema_version, no role) lazily decodes with RoleLeader/RoleMember.
	v1Raw, err := bson.Marshal(bson.M{
		"_id":     int64(50),
		"version": int64(3),
		"closed":  false,
		"leader":  int64(17),
		"members": []bson.M{
			{"uid": int64(17), "sid": int64(1)},
			{"uid": int64(18), "sid": int64(2)},
		},
		"applicants": []bson.M{
			{"uid": int64(19), "sid": int64(3)},
		},
	})
	require.NoError(t, err)
	decoded, err := decodeGuild(v1Raw, 50)
	require.NoError(t, err)
	require.Equal(t, SchemaVersionV1, decoded.SchemaVersion)
	require.Equal(t, MaxMembersV1, decoded.MaxMembers)
	require.Equal(t, RoleLeader, decoded.Members[0].Role)
	require.Equal(t, RoleMember, decoded.Members[1].Role)
	require.Equal(t, RoleApplicant, decoded.roleOf(19))

	// 2. v2 Create -> Apply -> Approve -> Detail round-trip across multiple SIDs and 200-member cap.
	node := newFakeNode("boot-v2")
	store := newMemoryStore(node)
	rt := New(store, node)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	leaderB, err := rt.Bind(t.Context(), 101, 17, 1, true)
	require.NoError(t, err)
	defer leaderB.Close()

	createRaw, err := leaderB.Execute(t.Context(), SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{
		Name:       "Vanguard",
		MaxMembers: 200,
	}))
	require.NoError(t, err)
	sc := mustUnmarshalGuildReply(t, createRaw)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, sc.Code)
	require.Equal(t, int64(1), sc.Version)
	require.Equal(t, int64(17), sc.LeaderUid)
	require.Equal(t, uint32(200), sc.MaxMembers)
	require.Equal(t, "Vanguard", sc.Name)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, sc.Role)
	require.Len(t, sc.Members, 1)

	// Applicant from SID=7 applies to the same guild.
	appB, err := rt.Bind(t.Context(), 101, 88, 7, false)
	require.NoError(t, err)
	defer appB.Close()
	appRaw, err := appB.Execute(t.Context(), SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{Note: "hi"}))
	require.NoError(t, err)
	appSC := mustUnmarshalGuildReply(t, appRaw)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, appSC.Code)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_APPLICANT, appSC.Role)
	require.Empty(t, appSC.Members)
	require.Empty(t, appSC.Applicants)

	// Leader approves applicant 88.
	apprRaw, err := leaderB.Execute(t.Context(), SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 88}))
	require.NoError(t, err)
	apprSC := mustUnmarshalGuildReply(t, apprRaw)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, apprSC.Code)
	require.Len(t, apprSC.Members, 2)
	require.Equal(t, int64(7), apprSC.Members[1].Sid)
	require.Empty(t, apprSC.Applicants)

	// Multi-guild invariant: same UID 17 on SID=1 creates a second guild 102!
	leaderB2, err := rt.Bind(t.Context(), 102, 17, 1, true)
	require.NoError(t, err)
	defer leaderB2.Close()
	createRaw2, err := leaderB2.Execute(t.Context(), SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Second"}))
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, mustUnmarshalGuildReply(t, createRaw2).Code)

	// v2 guild with >2 members safely refuses v1 encodeOK without binary overflow.
	big := State{
		ID:            200,
		Version:       1,
		SchemaVersion: SchemaVersionV2,
		Leader:        1,
		MaxMembers:    200,
		Members:       make([]Participant, 200),
	}
	for i := range 200 {
		role := RoleMember
		if i == 0 {
			role = RoleLeader
		}
		big.Members[i] = Participant{UID: int64(i + 1), SID: 1, Role: role}
	}
	v1Err := encodeOK(big, 1)
	require.Equal(t, []byte{WireVersion, CodeInvalid}, v1Err)

	// v2 reply carries all 200 members cleanly well under 4 MiB.
	v2Big := encodeV2Reply(big, 1, 0)
	require.Less(t, len(v2Big), 6000)
	bigSC := mustUnmarshalGuildReply(t, v2Big)
	require.Len(t, bigSC.Members, 200)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, bigSC.Role)

	// Verify non-first leader position is valid in v2 BSON decoding.
	big.Members[0], big.Members[199] = big.Members[199], big.Members[0]
	v2Doc := toSaveSet(big)
	v2Doc["_id"] = int64(200)
	v2Doc["version"] = int64(5)
	v2Raw, err := bson.Marshal(v2Doc)
	require.NoError(t, err)
	reloaded, err := decodeGuild(v2Raw, 200)
	require.NoError(t, err)
	require.Equal(t, int64(1), reloaded.Leader)
	require.Equal(t, RoleLeader, reloaded.roleOf(1))
	require.Equal(t, RoleMember, reloaded.roleOf(200))
	require.Equal(t, 200, len(reloaded.Members))
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestGuildMongoRelaxAcceptsExtraCollectionAndIndex(t *testing.T) {
	uuid := testGuildUUIDBytes()
	t.Setenv(EnvEnabled, "1")
	t.Setenv(EnvCollectionUUID, testGuildUUIDHex)
	t.Setenv(EnvMongoSource, testGuildSource)

	var primaryCmds []string
	primaryDB := mockClientWithReplies(t, PrimaryDatabaseName, &primaryCmds)
	otherUUID := [16]byte{9, 8, 7, 6}
	extraColl := bson.M{
		"name":    "guild_directory",
		"type":    "collection",
		"options": bson.D{},
		"info":    bson.M{"readOnly": false, "uuid": bson.Binary{Subtype: 4, Data: otherUUID[:]}},
	}
	dep := newTrackingMockDeployment(
		guildAuthReply(RuntimeUser, AuthSource, exactGuildPrivileges()),
		guildCollectionsReply(uuid, extraColl),
		guildIndexesReply(bson.D{
			{Key: "v", Value: int32(2)},
			{Key: "key", Value: bson.D{{Key: "leader", Value: int32(1)}}},
			{Key: "name", Value: "leader_1"},
		}),
		guildCollectionsReply(uuid, extraColl),
	)
	rt, cleanup, err := openProduction(primaryDB, newFakeNode("boot-relax"), attachTrackingDeployment(dep))
	require.NoError(t, err, "extra collection and index must be allowed")
	require.NotNil(t, rt)
	cleanup()
	require.Empty(t, primaryCmds)
}

func TestGuildV2ContextCancelledReturnsError(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-cancel")
	store := newMemoryStore(node)
	rt := New(store, node)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()
	b, err := rt.Bind(t.Context(), 301, 1, 1, true)
	require.NoError(t, err)
	defer b.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = b.Execute(ctx, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{}))
	require.ErrorIs(t, err, context.Canceled)
}

func TestGuildRollingWriteV1ToV2Transition(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-write-v1")
	store := newMemoryStore(node)
	rt := New(store, node)
	rt.SetWriteV1(true)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	// Stage 1: v1 create writes v1-only BSON (no schema_version).
	g, err := rt.Bind(t.Context(), 991, 1, 1, true)
	require.NoError(t, err)
	defer g.Close()
	rawV1, err := g.Execute(t.Context(), SeqCreate, []byte{1})
	require.NoError(t, err)
	require.Equal(t, CodeOK, rawV1[1])

	store.mu.Lock()
	_, hasSchemaVer := store.docs[991]["schema_version"]
	store.mu.Unlock()
	require.False(t, hasSchemaVer)

	// Stage 1: v2 mutation is rejected with UNAVAILABLE, v2 Detail read still works.
	bad := execV2(t, g, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_UNAVAILABLE, bad.Code)
	det := execV2(t, g, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, det.Code)
	require.Equal(t, int64(1), det.LeaderUid)

	// Stage 2: flip writeV1 off -> v2 mutations succeed and persist schema_version=2.
	rt.SetWriteV1(false)
	app, err := rt.Bind(t.Context(), 991, 2, 1, false)
	require.NoError(t, err)
	defer app.Close()
	okApp := execV2(t, app, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, okApp.Code)

	store.mu.Lock()
	sv, hasSchemaVer := store.docs[991]["schema_version"]
	store.mu.Unlock()
	require.True(t, hasSchemaVer)
	require.Equal(t, SchemaVersionV2, sv)
}
