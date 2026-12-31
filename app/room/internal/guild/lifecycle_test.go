package guild

import (
	"testing"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
)

func execV2(t *testing.T, b *Binding, seq int32, req []byte) *climsg.SCGuildReply {
	t.Helper()
	raw, err := b.Execute(t.Context(), seq, req)
	require.NoError(t, err)
	return mustUnmarshalGuildReply(t, raw)
}

func TestGuildV2MemberLifecycleAndReloadAndMultiGuild(t *testing.T) {
	t.Parallel()

	node := newFakeNode("boot-r81")
	store := newMemoryStore(node)
	rt := New(store, node)

	leader, err := rt.Bind(t.Context(), 501, 10, 1, true)
	require.NoError(t, err)
	sc := execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Iron"}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, sc.Code)

	// User 20 (SID 2) applies, is rejected, re-applies, and is approved.
	u20, err := rt.Bind(t.Context(), 501, 20, 2, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, u20, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)

	// Regular/visitor/applicant cannot reject.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, u20, SeqV2Reject, mustMarshalProto(t, &climsg.CSGuildReject{TargetUid: 20})).Code)
	// Leader rejects 20.
	rejSC := execV2(t, leader, SeqV2Reject, mustMarshalProto(t, &climsg.CSGuildReject{TargetUid: 20}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, rejSC.Code)
	require.Empty(t, rejSC.Applicants)
	// Rejecting again returns NotFound.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_NOT_FOUND, execV2(t, leader, SeqV2Reject, mustMarshalProto(t, &climsg.CSGuildReject{TargetUid: 20})).Code)

	// User 20 re-applies and leader approves.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, u20, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 20})).Code)

	// User 30 (SID 3) joins too.
	u30, err := rt.Bind(t.Context(), 501, 30, 3, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, u30, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 30})).Code)

	// Member 20 cannot kick 30; Leader cannot kick self; Leader cannot leave.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, u20, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 30})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_INVALID, execV2(t, leader, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 10})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_CONFLICT, execV2(t, leader, SeqV2Leave, mustMarshalProto(t, &climsg.CSGuildLeave{})).Code)

	// Member 20 leaves voluntarily; leaving again returns NotFound.
	leaveSC := execV2(t, u20, SeqV2Leave, mustMarshalProto(t, &climsg.CSGuildLeave{}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, leaveSC.Code)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_VISITOR, leaveSC.Role)
	require.Empty(t, leaveSC.Members)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_NOT_FOUND, execV2(t, u20, SeqV2Leave, mustMarshalProto(t, &climsg.CSGuildLeave{})).Code)

	// Leader kicks 30; kicking again returns NotFound.
	kickSC := execV2(t, leader, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 30}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, kickSC.Code)
	require.Len(t, kickSC.Members, 1)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_NOT_FOUND, execV2(t, leader, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 30})).Code)

	// Multi-guild invariant: user 20 joins a second guild 502 while leader 10 also joins 502.
	leader502, err := rt.Bind(t.Context(), 502, 10, 1, true)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader502, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Silver"})).Code)
	u20_502, err := rt.Bind(t.Context(), 502, 20, 7, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, u20_502, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader502, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 20})).Code)

	// Cold reload consistency: stop runtime, open fresh runtime against same store.
	leader.Close()
	u20.Close()
	u30.Close()
	leader502.Close()
	u20_502.Close()
	require.NoError(t, rt.Stop(t.Context()))

	rt2 := New(store, node)
	defer func() { require.NoError(t, rt2.Stop(t.Context())) }()
	re501, err := rt2.Bind(t.Context(), 501, 10, 1, false)
	require.NoError(t, err)
	defer re501.Close()
	d501 := execV2(t, re501, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Len(t, d501.Members, 1)
	require.Equal(t, int64(10), d501.Members[0].Uid)

	re502, err := rt2.Bind(t.Context(), 502, 20, 7, false)
	require.NoError(t, err)
	defer re502.Close()
	d502 := execV2(t, re502, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Len(t, d502.Members, 2)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_MEMBER, d502.Role)
}
