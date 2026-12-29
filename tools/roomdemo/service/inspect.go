package main

import (
	"context"
	"errors"
	"slices"
	"strconv"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"google.golang.org/protobuf/proto"
)

func inspectRoom(ctx context.Context, owner participant, guestID, id, kind int64) (string, error) {
	if ctx == nil || ctx.Err() != nil || owner == nil {
		return "", errors.New("无法发起房间查询")
	}
	r := room{id: id, kind: kind, owner: owner.UID(), guest: guestID}
	if r.owner <= 0 || guestID <= 0 || r.owner == guestID || id <= 0 || kind <= 0 {
		return "", errors.New("身份或房间参数无效")
	}
	out, err := r.detail(ctx, owner)
	if err != nil || ctx.Err() != nil {
		return "", errors.New("房间查询未完成")
	}
	if out.Code == msg.SCRoomDetail_ErrRoomNotFound && out.Room == nil {
		return "", errors.New("未找到房间，可能已关闭，不能据此复用房号")
	}
	if out.Code != msg.SCRoomDetail_Succeeded {
		return "", errors.New("房间查询响应异常")
	}
	if err := r.checkOwnerView(out.Room); err != nil {
		return "", err
	}
	state := r.guestStatus(out.Room)
	if ctx.Err() != nil {
		return "", errors.New("房间查询已中止")
	}
	return state, nil
}

func (r room) guestStatus(v *msg.RoomProto) string {
	pending := slices.Contains(v.Requests, r.guest)
	invited := slices.Contains(v.Invitees, r.guest)
	switch {
	case v.Members[r.guest] != nil:
		return "访客已加入"
	case pending && invited:
		return "访客待审，另有邀请"
	case pending:
		return "访客待审"
	case invited:
		return "访客已获邀请，当前无入房申请"
	default:
		return "当前未见访客记录，无法判断此前写入结果"
	}
}

func (r room) checkOwnerView(v *msg.RoomProto) error {
	b := v.GetBasic()
	if b.GetId() != r.id || b.GetRoomType() != r.kind || b.GetCreatedAt() <= 0 {
		return errors.New("房间基本信息不符")
	}
	owner := v.Members[r.owner]
	if b.Creator.GetId() != strconv.FormatInt(r.owner, 10) ||
		!proto.Equal(owner.GetUser(), b.Creator) || owner.GetJoinedAt() != b.CreatedAt {
		return errors.New("房主完整视图当前不可见")
	}
	for uid, m := range v.Members {
		if uid <= 0 || m.GetUser().GetId() != strconv.FormatInt(uid, 10) || m.GetJoinedAt() < b.CreatedAt {
			return errors.New("房间成员信息异常")
		}
	}
	// A user may have both a request and an invitation, but only one of each.
	for _, list := range [][]int64{v.Requests, v.Invitees} {
		seen := make(map[int64]bool, len(list))
		for _, uid := range list {
			if uid <= 0 || seen[uid] || v.Members[uid] != nil {
				return errors.New("房间申请或邀请信息异常")
			}
			seen[uid] = true
		}
	}
	return nil
}
