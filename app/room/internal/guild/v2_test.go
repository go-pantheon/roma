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

	// Stage 1: v1 create writes v1-only BSON (no schema_version) with leader and closed fields.
	g, err := rt.Bind(t.Context(), 991, 1, 1, true)
	require.NoError(t, err)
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

	// Stage 1 cold reload: stop rt and reload via a fresh Runtime over the same store.
	g.Close()
	require.NoError(t, rt.Stop(t.Context()))

	rt2 := New(store, node)
	rt2.SetWriteV1(true)
	defer func() { require.NoError(t, rt2.Stop(t.Context())) }()
	reloaded, err := rt2.Bind(t.Context(), 991, 1, 1, false)
	require.NoError(t, err)
	defer reloaded.Close()
	detReloaded := execV2(t, reloaded, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, detReloaded.Code)
	require.Equal(t, int64(1), detReloaded.LeaderUid)
	require.Len(t, detReloaded.Members, 1)

	// Stage 2: flip writeV1 off -> v2 mutations succeed and persist schema_version=2.
	rt2.SetWriteV1(false)
	app, err := rt2.Bind(t.Context(), 991, 2, 1, false)
	require.NoError(t, err)
	defer app.Close()
	okApp := execV2(t, app, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, okApp.Code)

	store.mu.Lock()
	sv, hasSchemaVer := store.docs[991]["schema_version"]
	store.mu.Unlock()
	require.True(t, hasSchemaVer)
	require.Equal(t, SchemaVersionV2, sv)

	// Rollback safety: re-enabling writeV1 rejects v1 mutations on v2 docs without corrupting them.
	rt2.SetWriteV1(true)
	app3, err := rt2.Bind(t.Context(), 991, 3, 1, false)
	require.NoError(t, err)
	defer app3.Close()
	rejV1, err := app3.Execute(t.Context(), SeqApply, []byte{1})
	require.NoError(t, err)
	require.Equal(t, CodeUnavailable, rejV1[1])
	readV1, err := app3.Execute(t.Context(), SeqDetail, []byte{1})
	require.NoError(t, err)
	require.Equal(t, CodeOK, readV1[1])
}

func TestGuildV1ToV2MutationsColdReload(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-v1-to-v2")
	store := newMemoryStore(node)

	seedV1Guild := func(id int64) {
		t.Helper()
		rt := New(store, node)
		rt.SetWriteV1(true)
		leader, err := rt.Bind(t.Context(), id, 1, 1, true)
		require.NoError(t, err)
		raw, err := leader.Execute(t.Context(), SeqCreate, []byte{1})
		require.NoError(t, err)
		require.Equal(t, CodeOK, raw[1])
		member, err := rt.Bind(t.Context(), id, 2, 1, false)
		require.NoError(t, err)
		raw, err = member.Execute(t.Context(), SeqApply, []byte{1})
		require.NoError(t, err)
		require.Equal(t, CodeOK, raw[1])
		approve := make([]byte, 9)
		approve[0] = WireVersion
		approve[8] = 2
		raw, err = leader.Execute(t.Context(), SeqApprove, approve)
		require.NoError(t, err)
		require.Equal(t, CodeOK, raw[1])
		member.Close()
		leader.Close()
		require.NoError(t, rt.Stop(t.Context()))
	}

	// Guild A: v1 -> SeqV2SetRole -> cold reload preserves officer role.
	seedV1Guild(1001)
	rtA := New(store, node)
	bA, err := rtA.Bind(t.Context(), 1001, 1, 1, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, bA, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{
		TargetUid: 2,
		Role:      climsg.GuildRole_GUILD_ROLE_OFFICER,
	})).Code)
	bA.Close()
	require.NoError(t, rtA.Stop(t.Context()))

	rtA2 := New(store, node)
	defer func() { require.NoError(t, rtA2.Stop(t.Context())) }()
	bA2, err := rtA2.Bind(t.Context(), 1001, 1, 1, false)
	require.NoError(t, err)
	defer bA2.Close()
	detA := execV2(t, bA2, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, detA.Code)
	require.Len(t, detA.Members, 2)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_OFFICER, detA.Members[1].Role)

	// Guild B: v1 -> SeqV2PostMessage -> cold reload preserves message history.
	seedV1Guild(1002)
	rtB := New(store, node)
	bB, err := rtB.Bind(t.Context(), 1002, 1, 1, false)
	require.NoError(t, err)
	rawMsg, err := bB.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: "hello-v2"}))
	require.NoError(t, err)
	var postResp climsg.SCGuildMessagesReply
	require.NoError(t, proto.Unmarshal(rawMsg, &postResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, postResp.Code)
	bB.Close()
	require.NoError(t, rtB.Stop(t.Context()))

	rtB2 := New(store, node)
	defer func() { require.NoError(t, rtB2.Stop(t.Context())) }()
	bB2, err := rtB2.Bind(t.Context(), 1002, 1, 1, false)
	require.NoError(t, err)
	defer bB2.Close()
	rawList, err := bB2.Execute(t.Context(), SeqV2ListMessages, mustMarshalProto(t, &climsg.CSGuildListMessages{}))
	require.NoError(t, err)
	var listResp climsg.SCGuildMessagesReply
	require.NoError(t, proto.Unmarshal(rawList, &listResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, listResp.Code)
	require.Len(t, listResp.Messages, 1)
	require.Equal(t, "hello-v2", listResp.Messages[0].Content)

	// Guild C: v1 -> SeqV2TransferLeader -> cold reload preserves new leader without members[0] corruption.
	seedV1Guild(1003)
	rtC := New(store, node)
	bC, err := rtC.Bind(t.Context(), 1003, 1, 1, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, bC, SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 2})).Code)
	bC.Close()
	require.NoError(t, rtC.Stop(t.Context()))

	rtC2 := New(store, node)
	defer func() { require.NoError(t, rtC2.Stop(t.Context())) }()
	bC2, err := rtC2.Bind(t.Context(), 1003, 2, 1, false)
	require.NoError(t, err)
	defer bC2.Close()
	detC := execV2(t, bC2, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, detC.Code)
	require.Equal(t, int64(2), detC.LeaderUid)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, detC.Role)
}
