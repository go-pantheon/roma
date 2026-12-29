package main

import (
	"context"
	"errors"
	"strconv"
	"testing"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type script struct {
	t     *testing.T
	step  int
	fault string
}

type peer struct {
	*script
	id int64
}

func (p peer) UID() int64 { return p.id }

func (p peer) Room(_ context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	p.step++
	require.Equal(p.t, int64(901), id)
	expected := []seq.RoomSeq{seq.RoomSeq_RoomDetail, seq.RoomSeq_CreateRoom, seq.RoomSeq_RequestToJoinRoom, seq.RoomSeq_RoomDetail, seq.RoomSeq_ApproveRequestToJoinRoom, seq.RoomSeq_RoomDetail, seq.RoomSeq_RoomDetail}
	require.LessOrEqual(p.t, p.step, len(expected))
	require.Equal(p.t, expected[p.step-1], op)
	require.Equal(p.t, []int64{17, 17, 82, 17, 17, 17, 82}[p.step-1], p.id)
	user := func(uid int64) *msg.UserBasicProto { return &msg.UserBasicProto{Id: strconv.FormatInt(uid, 10)} }
	view := &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: id, RoomType: 4, Creator: user(17), CreatedAt: 11},
		Members: map[int64]*msg.RoomMemberProto{17: {User: user(17), JoinedAt: 11}}}
	switch r := out.(type) {
	case *msg.SCRoomDetail:
		r.Code = msg.SCRoomDetail_Succeeded
	case *msg.SCCreateRoom:
		r.Code = msg.SCCreateRoom_Succeeded
	case *msg.SCRequestToJoinRoom:
		r.Code = msg.SCRequestToJoinRoom_Succeeded
	case *msg.SCApproveRequestToJoinRoom:
		r.Code = msg.SCApproveRequestToJoinRoom_Succeeded
	}
	switch p.step {
	case 1:
		if p.fault == "unavailable" {
			return client.ErrTransport
		}
		if p.fault == "existing" {
			out.(*msg.SCRoomDetail).Room = view
			return nil
		}
		out.(*msg.SCRoomDetail).Code = msg.SCRoomDetail_ErrRoomNotFound
	case 2:
		require.Equal(p.t, int64(4), in.(*msg.CSCreateRoom).RoomType)
		if p.fault == "closed" {
			out.(*msg.SCCreateRoom).Code = msg.SCCreateRoom_ErrAlreadyInRoom
			return nil
		}
		if p.fault == "wrong creator" {
			view.Basic.Creator = user(82)
		}
		if p.fault == "wrong room" {
			view.Basic.Id++
		}
		out.(*msg.SCCreateRoom).Room = view
	case 3:
		require.Equal(p.t, id, in.(*msg.CSRequestToJoinRoom).RoomId)
		if p.fault == "rejected" {
			out.(*msg.SCRequestToJoinRoom).Code = msg.SCRequestToJoinRoom_ErrRoomNotFound
		}
	case 4:
		view.Requests = []int64{82}
		if p.fault == "wrong request" {
			view.Requests = []int64{83}
		}
		out.(*msg.SCRoomDetail).Room = view
	case 5:
		require.Equal(p.t, int64(82), in.(*msg.CSApproveRequestToJoinRoom).UserId)
		if p.fault == "unknown" {
			return errors.Join(client.ErrOutcomeUnknown, errors.New("private reply"))
		}
	case 6, 7:
		view.Members[82] = &msg.RoomMemberProto{User: user(82), JoinedAt: 12}
		if p.fault == "divergent" && p.step == 7 {
			view.Members[82].JoinedAt++
		}
		if p.fault == "wrong member" {
			view.Members[82].User = user(83)
		}
		out.(*msg.SCRoomDetail).Room = view
	}
	if r, ok := in.(*msg.CSRoomDetail); ok {
		require.Equal(p.t, id, r.RoomId)
	}
	return nil
}

func TestRoomFlow(t *testing.T) {
	t.Parallel()
	for fault, count := range map[string]int{"": 7, "same uid": 0, "existing": 1, "closed": 2, "unavailable": 1, "wrong creator": 2, "wrong room": 2, "rejected": 3, "wrong request": 4, "unknown": 5, "wrong member": 6, "divergent": 7} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			s := &script{t: t, fault: fault}
			owner, guest := peer{s, 17}, peer{s, 82}
			if fault == "same uid" {
				guest.id = 17
			}
			err := roomFlow(t.Context(), owner, guest, 901, 4)
			if fault == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private reply")
			}
			require.Equal(t, count, s.step)
		})
	}
}
