package clientwire

import (
	"encoding/binary"
	"strings"
	"testing"

	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/stretchr/testify/require"
)

func encodeTestOKReply(ver int64, role byte, members, applicants []GuildParticipant) []byte {
	buf := make([]byte, 0, 13+16*(len(members)+len(applicants)))
	buf = append(buf, GuildWireVersion, GuildCodeOK)
	buf = binary.BigEndian.AppendUint64(buf, uint64(ver))
	buf = append(buf, role, byte(len(members)))
	for _, m := range members {
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.SID))
	}
	buf = append(buf, byte(len(applicants)))
	for _, a := range applicants {
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.SID))
	}
	return buf
}

func TestAnnouncementValidation(t *testing.T) {
	t.Parallel()

	p := &clipkt.Packet{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte("系统维护通知 #1")}
	text, err := ValidateAnnouncementPacket(p)
	require.NoError(t, err)
	require.Equal(t, "系统维护通知 #1", text)

	badPackets := []*clipkt.Packet{
		nil,
		{Mod: AnnouncementMod, Seq: 0, Data: []byte("ok")},
		{Mod: GuildMod, Seq: AnnouncementSeq, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Compress: true, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, FragId: 1, FragCount: 2, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Ver: 1, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, DataVersion: 1, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Obj: 72, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, RouteId: 72, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Index: 1, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, ConnId: 1, Data: []byte("ok")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: nil},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte(strings.Repeat("a", MaxAnnouncementBytes+1))},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte{0xff, 0xfe}},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte("hello\nworld")},
		{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte("hello\x00world")},
	}
	for _, bad := range badPackets {
		_, err := ValidateAnnouncementPacket(bad)
		require.Error(t, err)
	}
}

func TestGuildRequestAndReplyCodec(t *testing.T) {
	t.Parallel()

	for _, op := range []int32{GuildSeqCreate, GuildSeqApply, GuildSeqDetail} {
		raw, err := EncodeGuildRequest(op, 0)
		require.NoError(t, err)
		require.Equal(t, []byte{GuildWireVersion}, raw)
		target, ok := DecodeGuildRequest(op, raw)
		require.True(t, ok)
		require.Zero(t, target)

		_, err = EncodeGuildRequest(op, 18)
		require.Error(t, err)
		_, ok = DecodeGuildRequest(op, []byte{1, 0})
		require.False(t, ok)
		_, ok = DecodeGuildRequest(op, []byte{2})
		require.False(t, ok)
	}

	raw, err := EncodeGuildRequest(GuildSeqApprove, 18)
	require.NoError(t, err)
	require.Len(t, raw, 9)
	target, ok := DecodeGuildRequest(GuildSeqApprove, raw)
	require.True(t, ok)
	require.EqualValues(t, 18, target)

	_, err = EncodeGuildRequest(GuildSeqApprove, 0)
	require.Error(t, err)
	_, err = EncodeGuildRequest(GuildSeqApprove, -5)
	require.Error(t, err)
	_, ok = DecodeGuildRequest(GuildSeqApprove, []byte{1})
	require.False(t, ok)

	for code := GuildCodeForbidden; code <= GuildCodeInvalid; code++ {
		errRaw := EncodeGuildErrorReply(code)
		got, err := DecodeGuildReply(errRaw)
		require.NoError(t, err)
		require.Equal(t, code, got.Code)
		_, err = DecodeGuildReply(append(errRaw, 0))
		require.Error(t, err)
	}

	_, err = DecodeGuildReply([]byte{1})
	require.Error(t, err)
	_, err = DecodeGuildReply([]byte{2, 1})
	require.Error(t, err)
	_, err = DecodeGuildReply([]byte{1, 7})
	require.Error(t, err)

	leader := GuildParticipant{UID: 17, SID: 1}
	member := GuildParticipant{UID: 18, SID: 2}
	app := GuildParticipant{UID: 19, SID: 3}
	okRaw := encodeTestOKReply(4, GuildRoleLeader, []GuildParticipant{leader, member}, []GuildParticipant{app})
	got, err := DecodeGuildReply(okRaw)
	require.NoError(t, err)
	require.Equal(t, GuildCodeOK, got.Code)
	require.EqualValues(t, 4, got.Version)
	require.Equal(t, GuildRoleLeader, got.Role)
	require.Equal(t, []GuildParticipant{leader, member}, got.Members)
	require.Equal(t, []GuildParticipant{app}, got.Applicants)

	badOK := [][]byte{
		encodeTestOKReply(0, GuildRoleVisitor, nil, nil),
		encodeTestOKReply(1, 9, nil, nil),
		encodeTestOKReply(1, GuildRoleVisitor, []GuildParticipant{leader}, nil),
		encodeTestOKReply(1, GuildRoleApplicant, []GuildParticipant{leader}, nil),
		encodeTestOKReply(1, GuildRoleMember, []GuildParticipant{leader}, []GuildParticipant{app}),
		encodeTestOKReply(1, GuildRoleLeader, nil, nil),
		encodeTestOKReply(1, GuildRoleLeader, []GuildParticipant{leader, leader}, nil),
		encodeTestOKReply(1, GuildRoleLeader, []GuildParticipant{leader}, []GuildParticipant{leader}),
		encodeTestOKReply(1, GuildRoleLeader, []GuildParticipant{{UID: 0, SID: 1}}, nil),
		append(okRaw, 0x00),
	}
	for _, bad := range badOK {
		_, err := DecodeGuildReply(bad)
		require.Error(t, err)
	}
	require.Error(t, ValidateGuildPacketHeader(&clipkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Ver: 1}))
	require.Error(t, ValidateGuildPacketHeader(&clipkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, DataVersion: 1}))
	require.NoError(t, ValidateGuildPacketHeader(&clipkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail}))
}

func TestValidateGuildReplyForOperationInvariants(t *testing.T) {
	t.Parallel()

	p17 := GuildParticipant{UID: 17, SID: 1}
	p18 := GuildParticipant{UID: 18, SID: 2}
	p19 := GuildParticipant{UID: 19, SID: 3}

	// Valid positive & idempotent cases.
	require.NoError(t, ValidateGuildReplyForOperation(17, GuildSeqCreate, 0, GuildReply{Code: GuildCodeOK, Version: 1, Role: GuildRoleLeader, Members: []GuildParticipant{p17}}))
	require.NoError(t, ValidateGuildReplyForOperation(17, GuildSeqCreate, 0, GuildReply{Code: GuildCodeOK, Version: 4, Role: GuildRoleLeader, Members: []GuildParticipant{p17, p18}, Applicants: []GuildParticipant{p19}}))
	require.NoError(t, ValidateGuildReplyForOperation(18, GuildSeqApply, 0, GuildReply{Code: GuildCodeOK, Version: 2, Role: GuildRoleApplicant}))
	require.NoError(t, ValidateGuildReplyForOperation(18, GuildSeqApply, 0, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleMember, Members: []GuildParticipant{p17, p18}}))
	require.NoError(t, ValidateGuildReplyForOperation(17, GuildSeqApply, 0, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleLeader, Members: []GuildParticipant{p17, p18}}))
	require.NoError(t, ValidateGuildReplyForOperation(17, GuildSeqApprove, 18, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleLeader, Members: []GuildParticipant{p17, p18}}))
	require.NoError(t, ValidateGuildReplyForOperation(17, GuildSeqApprove, 17, GuildReply{Code: GuildCodeOK, Version: 1, Role: GuildRoleLeader, Members: []GuildParticipant{p17}}))
	require.NoError(t, ValidateGuildReplyForOperation(18, GuildSeqDetail, 0, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleMember, Members: []GuildParticipant{p17, p18}}))
	require.NoError(t, ValidateGuildReplyForOperation(19, GuildSeqDetail, 0, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleVisitor}))
	require.NoError(t, ValidateGuildReplyForOperation(18, GuildSeqApprove, 18, GuildReply{Code: GuildCodeForbidden}))

	// Invalid business invariant violations.
	require.Error(t, ValidateGuildReplyForOperation(17, GuildSeqCreate, 0, GuildReply{Code: GuildCodeOK, Version: 1, Role: GuildRoleVisitor}))
	require.Error(t, ValidateGuildReplyForOperation(17, GuildSeqCreate, 0, GuildReply{Code: GuildCodeOK, Version: 1, Role: GuildRoleLeader, Members: []GuildParticipant{p18}}))
	require.Error(t, ValidateGuildReplyForOperation(17, GuildSeqCreate, 0, GuildReply{Code: GuildCodeOK, Version: 1, Role: GuildRoleMember, Members: []GuildParticipant{p18, p17}}))
	require.Error(t, ValidateGuildReplyForOperation(18, GuildSeqApply, 0, GuildReply{Code: GuildCodeOK, Version: 2, Role: GuildRoleVisitor}))
	require.Error(t, ValidateGuildReplyForOperation(18, GuildSeqDetail, 0, GuildReply{Code: GuildCodeOK, Version: 2, Role: GuildRoleMember, Members: []GuildParticipant{p18}}))
	require.Error(t, ValidateGuildReplyForOperation(18, GuildSeqDetail, 0, GuildReply{Code: GuildCodeOK, Version: 2, Role: GuildRoleMember, Members: []GuildParticipant{p18, p17}}))
	require.Error(t, ValidateGuildReplyForOperation(18, GuildSeqDetail, 0, GuildReply{Code: GuildCodeOK, Version: 2, Role: GuildRoleMember, Members: []GuildParticipant{p17, p19}}))
	require.Error(t, ValidateGuildReplyForOperation(17, GuildSeqApprove, 18, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleLeader, Members: []GuildParticipant{p17}}))
	require.Error(t, ValidateGuildReplyForOperation(17, GuildSeqApprove, 18, GuildReply{Code: GuildCodeOK, Version: 3, Role: GuildRoleMember, Members: []GuildParticipant{p18, p17}}))
}
