package guild

import (
	"context"
	"errors"
	"testing"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestGuildV2RolesPermissionMatrixAndAtomicTransfer(t *testing.T) {
	t.Parallel()

	node := newFakeNode("boot-r82")
	store := newMemoryStore(node)
	rt := New(store, node)

	leader, err := rt.Bind(t.Context(), 601, 1, 1, true)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Citadel"})).Code)
	officer, err := rt.Bind(t.Context(), 601, 2, 1, false)
	require.NoError(t, err)
	member, err := rt.Bind(t.Context(), 601, 3, 1, false)
	require.NoError(t, err)
	officer2, err := rt.Bind(t.Context(), 601, 4, 1, false)
	require.NoError(t, err)
	applicant, err := rt.Bind(t.Context(), 601, 5, 1, false)
	require.NoError(t, err)
	visitor, err := rt.Bind(t.Context(), 601, 6, 1, false)
	require.NoError(t, err)
	for _, b := range []*Binding{officer, member, officer2} {
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, b, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	}
	for _, uid := range []int64{2, 3, 4} {
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: uid})).Code)
	}
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, applicant, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)

	// Promote 2 and 4 to Officer; non-leader cannot set role.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, member, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 3, Role: climsg.GuildRole_GUILD_ROLE_OFFICER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_INVALID, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 1, Role: climsg.GuildRole_GUILD_ROLE_OFFICER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_INVALID, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 2, Role: climsg.GuildRole_GUILD_ROLE_LEADER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 2, Role: climsg.GuildRole_GUILD_ROLE_OFFICER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 4, Role: climsg.GuildRole_GUILD_ROLE_OFFICER})).Code)

	// Officer sees members + applicants; member sees members only; applicant/visitor see empty.
	offDetail := execV2(t, officer, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_OFFICER, offDetail.Role)
	require.Len(t, offDetail.Members, 4)
	require.Len(t, offDetail.Applicants, 1)

	memDetail := execV2(t, member, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_MEMBER, memDetail.Role)
	require.Len(t, memDetail.Members, 4)
	require.Empty(t, memDetail.Applicants)

	appDetail := execV2(t, applicant, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_APPLICANT, appDetail.Role)
	require.Empty(t, appDetail.Members)
	require.Empty(t, appDetail.Applicants)

	visDetail := execV2(t, visitor, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_VISITOR, visDetail.Role)
	require.Empty(t, visDetail.Members)

	// Officer cannot kick leader/officer, cannot SetRole, cannot TransferLeader.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, officer, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 1})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, officer, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 4})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, officer, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 3, Role: climsg.GuildRole_GUILD_ROLE_OFFICER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, officer, SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 2})).Code)

	// Officer CAN reject applicant 5.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, officer, SeqV2Reject, mustMarshalProto(t, &climsg.CSGuildReject{TargetUid: 5})).Code)

	// Demote officer2 -> officer can now kick member 4.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 4, Role: climsg.GuildRole_GUILD_ROLE_MEMBER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, officer, SeqV2Kick, mustMarshalProto(t, &climsg.CSGuildKick{TargetUid: 4})).Code)

	// Atomic leader transfer 1 -> 3 (explicit Leader + Role, NOT members[0]).
	txSC := execV2(t, leader, SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 3}))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, txSC.Code)
	require.Equal(t, int64(3), txSC.LeaderUid)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_MEMBER, txSC.Role)

	// Old leader 1 is immediately forbidden; new leader 3 is immediately authorized.
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, leader, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 2, Role: climsg.GuildRole_GUILD_ROLE_MEMBER})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, member, SeqV2SetRole, mustMarshalProto(t, &climsg.CSGuildSetRole{TargetUid: 2, Role: climsg.GuildRole_GUILD_ROLE_MEMBER})).Code)

	// Reload from BSON verifies single explicit leader (UID 3, not members[0]).
	for _, b := range []*Binding{leader, officer, member, officer2, applicant, visitor} {
		b.Close()
	}
	require.NoError(t, rt.Stop(t.Context()))

	rt2 := New(store, node)
	defer func() { require.NoError(t, rt2.Stop(t.Context())) }()
	re3, err := rt2.Bind(t.Context(), 601, 3, 1, false)
	require.NoError(t, err)
	defer re3.Close()
	d3 := execV2(t, re3, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, int64(3), d3.LeaderUid)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, d3.Role)
	leaderCount := 0
	for _, m := range d3.Members {
		if m.Role == climsg.GuildRole_GUILD_ROLE_LEADER {
			leaderCount++
			require.Equal(t, int64(3), m.Uid)
		}
	}
	require.Equal(t, 1, leaderCount)
}

func TestGuildV2TransferSaveFailureLeavesStateIntact(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-r82-fail")
	store := newMemoryStore(node)
	rt := New(store, node)
	defer func() { _ = rt.Stop(t.Context()) }()

	leader, err := rt.Bind(t.Context(), 602, 1, 1, true)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{})).Code)
	m2, err := rt.Bind(t.Context(), 602, 2, 1, false)
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, m2, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 2})).Code)

	store.mu.Lock()
	store.onSave = func(context.Context, int64, int64, bson.M) error { return errors.New("injected save failure") }
	store.mu.Unlock()
	_, err = leader.Execute(t.Context(), SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 2}))
	require.Error(t, err)
	leader.Close()
	m2.Close()

	// Retire old boot after ambiguous save failure; new boot takes over and still sees leader 1.
	node.Retire()
	store.mu.Lock()
	store.onSave = nil
	delete(store.held, 602)
	store.mu.Unlock()
	node2 := newFakeNode("boot-r82-next")
	store.node = node2
	rt2 := New(store, node2)
	defer func() { require.NoError(t, rt2.Stop(t.Context())) }()
	re1, err := rt2.Bind(t.Context(), 602, 1, 1, false)
	require.NoError(t, err)
	defer re1.Close()
	d := execV2(t, re1, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Equal(t, int64(1), d.LeaderUid)
	require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, d.Role)
}
