package main

import (
	"context"
	"strconv"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"google.golang.org/protobuf/proto"
)

type reply[C ~int32] interface {
	proto.Message
	GetCode() C
}

func call[C ~int32](ctx context.Context, s *smoke, i int, op seq.RoomSeq, in proto.Message, out reply[C], want C, check func() error) error {
	due := time.Now()
	for !time.Now().Before(s.due[s.nextBeat()]) {
		if err := s.beat(ctx, s.nextBeat(), s.flowEnd); err != nil {
			return err
		}
	}
	route := s.roomID
	if op == seq.RoomSeq_RoomList {
		route = 0
	}
	stage := []string{"A.", "B."}[i] + op.String()
	return s.report.request(ctx, stage, due, s.flowEnd, func(ctx context.Context) error {
		if err := s.players[i].Room(ctx, route, op, in, out); err != nil {
			return err
		}
		if out.GetCode() != want {
			if out.GetCode() == 0 || op == seq.RoomSeq_RoomDetail && want == C(msg.SCRoomDetail_ErrRoomNotFound) {
				return client.ErrMismatch
			}
			return client.ErrRejected
		}
		if check != nil {
			return check()
		}
		return nil
	})
}

func (s *smoke) change(ctx context.Context, version int) error {
	switch version {
	case 1:
		out := new(msg.SCCreateRoom)
		return call(ctx, s, 0, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: s.kind}, out, msg.SCCreateRoom_Succeeded, func() error {
			s.created = out.Room.GetBasic().GetCreatedAt()
			now := time.Now().Unix()
			if s.created < now-5 || s.created > now+5 {
				return client.ErrMismatch
			}
			return s.view(out.Room, 0, version)
		})
	case 2:
		return call(ctx, s, 1, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: s.roomID}, new(msg.SCRequestToJoinRoom), msg.SCRequestToJoinRoom_Succeeded, nil)
	case 3:
		return call(ctx, s, 0, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: s.players[1].UID()}, new(msg.SCApproveRequestToJoinRoom), msg.SCApproveRequestToJoinRoom_Succeeded, nil)
	case 4:
		return call(ctx, s, 1, seq.RoomSeq_LeaveRoom, &msg.CSLeaveRoom{RoomId: s.roomID}, new(msg.SCLeaveRoom), msg.SCLeaveRoom_Succeeded, nil)
	case 5:
		return call(ctx, s, 0, seq.RoomSeq_CloseRoom, &msg.CSCloseRoom{RoomId: s.roomID}, new(msg.SCCloseRoom), msg.SCCloseRoom_Succeeded, nil)
	default:
		return client.ErrMismatch
	}
}

func (s *smoke) detail(ctx context.Context, i, version int) error {
	out := new(msg.SCRoomDetail)
	want := msg.SCRoomDetail_Succeeded
	if version == 5 {
		want = msg.SCRoomDetail_ErrRoomNotFound
	}
	return call(ctx, s, i, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: s.roomID}, out, want, func() error {
		return s.view(out.Room, i, version)
	})
}

func (s *smoke) basic() *msg.RoomBasicProto {
	return &msg.RoomBasicProto{Id: s.roomID, RoomType: s.kind, Creator: &msg.UserBasicProto{Id: strconv.FormatInt(s.players[0].UID(), 10)}, CreatedAt: s.created}
}

func (s *smoke) view(got *msg.RoomProto, i, version int) error {
	if version == 5 {
		if got != nil {
			return client.ErrMismatch
		}
		return nil
	}
	a, b := s.players[0].UID(), s.players[1].UID()
	want := &msg.RoomProto{Basic: s.basic()}
	if i == 0 || version == 3 {
		want.Members = map[int64]*msg.RoomMemberProto{a: {User: want.Basic.Creator, JoinedAt: s.created}}
	}
	if i == 0 && version == 2 {
		want.Requests = []int64{b}
	}
	if version == 3 {
		if i == 0 {
			s.joined = got.GetMembers()[b].GetJoinedAt()
			if s.joined < s.created || s.joined > time.Now().Unix()+5 {
				return client.ErrMismatch
			}
		}
		want.Members[b] = &msg.RoomMemberProto{User: &msg.UserBasicProto{Id: strconv.FormatInt(b, 10)}, JoinedAt: s.joined}
	}
	if !proto.Equal(got, want) {
		return client.ErrMismatch
	}
	return nil
}

func (s *smoke) list(ctx context.Context, open bool) error {
	out := new(msg.SCRoomList)
	const size = 100
	return call(ctx, s, 0, seq.RoomSeq_RoomList, &msg.CSRoomList{Page: 1, PageSize: size}, out, msg.SCRoomList_Succeeded, func() error {
		// The isolated directory has only the exercise and control rooms.
		if len(out.Rooms) >= size {
			return client.ErrMismatch
		}
		found := false
		for _, b := range out.Rooms {
			if b.GetId() <= 0 {
				return client.ErrMismatch
			}
			if b.Id == s.roomID {
				if found || !proto.Equal(b, s.basic()) {
					return client.ErrMismatch
				}
				found = true
			}
		}
		if found != open {
			return client.ErrMismatch
		}
		return nil
	})
}
