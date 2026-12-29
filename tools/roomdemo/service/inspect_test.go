package main

import (
	"context"
	"errors"
	"testing"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type inspectPeer struct {
	peer
	reply func(*msg.SCRoomDetail) error
}

func (p inspectPeer) Room(ctx context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	require.Zero(p.t, p.step)
	require.IsType(p.t, &msg.CSRoomDetail{}, in)
	require.IsType(p.t, &msg.SCRoomDetail{}, out)
	require.NoError(p.t, p.peer.Room(ctx, id, op, in, out))
	return p.reply(out.(*msg.SCRoomDetail))
}

func TestInspectRoom(t *testing.T) {
	t.Parallel()
	member := func(id string) *msg.RoomMemberProto {
		return &msg.RoomMemberProto{User: &msg.UserBasicProto{Id: id, Name: "private"}, JoinedAt: 11}
	}
	for _, tc := range []struct {
		name string
		edit func(*msg.RoomProto)
		want string
	}{
		{"unrelated", nil, "当前未见访客记录，无法判断此前写入结果"},
		{"joined", func(v *msg.RoomProto) { v.Members[82] = member("82") }, "访客已加入"},
		{"pending", func(v *msg.RoomProto) { v.Requests = []int64{84, 82} }, "访客待审"},
		{"invited", func(v *msg.RoomProto) { v.Invitees = []int64{84, 82} }, "访客已获邀请，当前无入房申请"},
		{"both", func(v *msg.RoomProto) { v.Requests, v.Invitees = []int64{82}, []int64{82} }, "访客待审，另有邀请"},
		{"missing basic", func(v *msg.RoomProto) { v.Basic = nil }, ""},
		{"wrong room", func(v *msg.RoomProto) { v.Basic.Id++ }, ""},
		{"wrong kind", func(v *msg.RoomProto) { v.Basic.RoomType++ }, ""},
		{"invalid creation", func(v *msg.RoomProto) { v.Basic.CreatedAt, v.Members[17].JoinedAt = 0, 0 }, ""},
		{"missing creator", func(v *msg.RoomProto) { v.Basic.Creator = nil }, ""},
		{"owner time", func(v *msg.RoomProto) { v.Members[17].JoinedAt++ }, ""},
		{"owner profile", func(v *msg.RoomProto) { v.Members[17].User.Name = "private" }, ""},
		{"nil member", func(v *msg.RoomProto) { v.Members[83] = nil }, ""},
		{"invalid key", func(v *msg.RoomProto) { v.Members[0] = member("0") }, ""},
		{"wrong uid", func(v *msg.RoomProto) { v.Members[83] = member("82") }, ""},
		{"noncanonical uid", func(v *msg.RoomProto) { v.Members[82] = member("082") }, ""},
		{"early join", func(v *msg.RoomProto) { v.Members[83].JoinedAt-- }, ""},
		{"invalid request", func(v *msg.RoomProto) { v.Requests = []int64{82, 0} }, ""},
		{"invalid invite", func(v *msg.RoomProto) { v.Invitees = []int64{-1} }, ""},
		{"duplicate request", func(v *msg.RoomProto) { v.Requests = []int64{84, 82, 84} }, ""},
		{"duplicate invite", func(v *msg.RoomProto) { v.Invitees = []int64{82, 82} }, ""},
		{"member request", func(v *msg.RoomProto) { v.Requests = []int64{83} }, ""},
		{"member invite", func(v *msg.RoomProto) { v.Members[82], v.Invitees = member("82"), []int64{82} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := inspectPeer{peer{&script{t: t, fault: "existing"}, 17}, func(out *msg.SCRoomDetail) error {
				v := out.Room
				v.Members[83] = member("83")
				v.Requests, v.Invitees = []int64{84}, []int64{84}
				if tc.edit != nil {
					tc.edit(v)
				}
				return nil
			}}
			state, err := inspectRoom(t.Context(), p, 82, 901, 4)
			require.Equal(t, 1, p.step)
			require.Equal(t, tc.want, state)
			if tc.want == "" {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestInspectFailure(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"missing", "conflict", "restricted", "other owner", "empty", "unknown", "transport", "cancel", "timeout"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := inspectPeer{peer{&script{t: t, fault: "existing"}, 17}, func(out *msg.SCRoomDetail) error {
				switch fault {
				case "missing":
					out.Code, out.Room = msg.SCRoomDetail_ErrRoomNotFound, nil
				case "conflict":
					out.Code = msg.SCRoomDetail_ErrRoomNotFound
				case "restricted":
					out.Room.Members = nil
				case "other owner":
					out.Room.Basic.Creator.Id = "83"
				case "empty":
					out.Room = nil
				case "unknown":
					out.Code = 99
				case "transport":
					return errors.New("private")
				case "cancel":
					cancel()
				case "timeout":
					return context.DeadlineExceeded
				}
				return nil
			}}
			state, err := inspectRoom(ctx, p, 82, 901, 4)
			require.Equal(t, 1, p.step)
			require.Empty(t, state)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.NotErrorIs(t, err, context.DeadlineExceeded)
			switch fault {
			case "missing":
				require.ErrorContains(t, err, "未找到")
				require.ErrorContains(t, err, "可能已关闭")
				require.ErrorContains(t, err, "不能")
			case "restricted", "other owner":
				require.ErrorContains(t, err, "当前不可见")
			default:
				require.NotContains(t, err.Error(), "未找到")
			}
		})
	}
}

func TestInspectNoRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	expired, stop := context.WithTimeout(ctx, -time.Second)
	defer stop()
	for _, tc := range []struct {
		ctx                    context.Context
		owner, guest, id, kind int64
	}{
		{ctx, 0, 82, 901, 4}, {ctx, 17, -1, 901, 4}, {ctx, 17, 17, 901, 4},
		{ctx, 17, 82, 0, 4}, {ctx, 17, 82, 901, -1},
		{stopped, 17, 82, 901, 4}, {expired, 17, 82, 901, 4},
	} {
		p := peer{&script{t: t}, tc.owner}
		state, err := inspectRoom(tc.ctx, p, tc.guest, tc.id, tc.kind)
		require.Error(t, err)
		require.Empty(t, state)
		require.Zero(t, p.step)
	}
}
