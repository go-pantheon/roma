package main

import (
	"context"
	"errors"
	"strconv"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

type participant interface {
	UID() int64
	Room(context.Context, int64, seq.RoomSeq, proto.Message, proto.Message) error
}

type room struct {
	id, kind, owner, guest int64
}

func (r room) detail(ctx context.Context, p participant) (*msg.SCRoomDetail, error) {
	out := new(msg.SCRoomDetail)
	err := p.Room(ctx, r.id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: r.id}, out)
	return out, err
}

// An idempotent CreateRoom can also succeed on an existing room owned by this user.
func (r room) create(ctx context.Context, p participant) (*msg.RoomProto, error) {
	before, err := r.detail(ctx, p)
	if err != nil || before.Code != msg.SCRoomDetail_ErrRoomNotFound || before.Room != nil {
		return nil, errors.New("无法确认房号未使用，未发送建房请求")
	}
	out := new(msg.SCCreateRoom)
	err = p.Room(ctx, r.id, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: r.kind}, out)
	if err != nil || out.Code != msg.SCCreateRoom_Succeeded {
		return nil, errors.New("建房未获成功确认")
	}
	v := out.Room
	b := v.GetBasic()
	member := v.GetMembers()[r.owner]
	if b.GetId() != r.id || b.GetRoomType() != r.kind || b.GetCreatedAt() <= 0 ||
		b.GetCreator().GetId() != strconv.FormatInt(r.owner, 10) ||
		!proto.Equal(member.GetUser(), b.Creator) || member.GetJoinedAt() != b.CreatedAt ||
		len(v.Members) != 1 || len(v.Requests)+len(v.Invitees) != 0 {
		return nil, errors.New("建房结果不符")
	}
	return v, nil
}

func (r room) approved(ctx context.Context, p participant, created *msg.RoomProto) (*msg.RoomProto, error) {
	out, err := r.detail(ctx, p)
	if err != nil || out.Code != msg.SCRoomDetail_Succeeded {
		return nil, errors.New("审批后重读失败")
	}
	v := out.Room
	guest := v.GetMembers()[r.guest]
	if !proto.Equal(v.GetBasic(), created.Basic) || len(v.Members) != 2 ||
		len(v.Requests)+len(v.Invitees) != 0 || !proto.Equal(v.Members[r.owner], created.Members[r.owner]) ||
		guest.GetUser().GetId() != strconv.FormatInt(r.guest, 10) || guest.GetJoinedAt() < created.Basic.CreatedAt {
		return nil, errors.New("审批后成员或房间信息不符")
	}
	return v, nil
}

func roomFlow(ctx context.Context, owner, guest participant, id, kind int64) error {
	r := room{id, kind, owner.UID(), guest.UID()}
	if r.owner <= 0 || r.guest <= 0 || r.owner == r.guest || id <= 0 || kind <= 0 {
		return errors.New("身份或房间参数无效")
	}
	created, err := r.create(ctx, owner)
	if err != nil {
		return err
	}
	request := new(msg.SCRequestToJoinRoom)
	err = guest.Room(ctx, id, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: id}, request)
	if err != nil || request.Code != msg.SCRequestToJoinRoom_Succeeded {
		return errors.New("入房申请未获成功确认")
	}
	pending, err := r.detail(ctx, owner)
	expected := proto.CloneOf(created)
	expected.Requests = []int64{r.guest}
	if err != nil || pending.Code != msg.SCRoomDetail_Succeeded || !proto.Equal(pending.Room, expected) {
		return errors.New("审批前房间或待审申请不符")
	}
	approved := new(msg.SCApproveRequestToJoinRoom)
	err = owner.Room(ctx, id, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: r.guest}, approved)
	if err != nil || approved.Code != msg.SCApproveRequestToJoinRoom_Succeeded {
		return errors.New("审批未获成功确认")
	}
	a, err := r.approved(ctx, owner, created)
	if err != nil {
		return err
	}
	b, err := r.approved(ctx, guest, created)
	if err != nil {
		return err
	}
	if !proto.Equal(a, b) {
		return errors.New("审批后双方重读的房间不一致")
	}
	return nil
}
