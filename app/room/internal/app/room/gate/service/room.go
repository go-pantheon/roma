package service

import (
	"context"
	"errors"
	"strconv"

	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/space"
)

type RoomService struct {
	msg.UnimplementedRoomServiceServer
	uc *biz.RoomUseCase
}

func NewRoomService(uc *biz.RoomUseCase) msg.RoomServiceServer {
	return &RoomService{uc: uc}
}

func user(id int64) *msg.UserBasicProto { return &msg.UserBasicProto{Id: strconv.FormatInt(id, 10)} }
func basic(s space.State) *msg.RoomBasicProto {
	return &msg.RoomBasicProto{Id: s.ID, RoomType: s.Kind, Creator: user(s.Owner), CreatedAt: s.CreatedAt}
}
func room(s space.State) *msg.RoomProto {
	p := &msg.RoomProto{Basic: basic(s), Members: make(map[int64]*msg.RoomMemberProto, len(s.Members)), Invitees: s.Invitees, Requests: s.Requests}
	for _, m := range s.Members {
		p.Members[m.UID] = &msg.RoomMemberProto{User: user(m.UID), JoinedAt: m.JoinedAt}
	}
	return p
}

func (s *RoomService) RoomList(ctx context.Context, in *msg.CSRoomList) (*msg.SCRoomList, error) {
	list, err := s.uc.List(ctx, in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	out := &msg.SCRoomList{Code: msg.SCRoomList_Succeeded}
	for _, v := range list {
		out.Rooms = append(out.Rooms, basic(v))
	}
	return out, nil
}
func (s *RoomService) RoomDetail(ctx context.Context, in *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	v, err := s.uc.Detail(ctx, in.RoomId)
	if errors.Is(err, space.ErrMissing) {
		return &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound}, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: room(v)}, nil
}
func (s *RoomService) CreateRoom(ctx context.Context, in *msg.CSCreateRoom) (*msg.SCCreateRoom, error) {
	if in.RoomType <= 0 {
		return &msg.SCCreateRoom{Code: msg.SCCreateRoom_ErrRoomTypeInvalid}, nil
	}
	v, err := s.uc.Execute(ctx, space.Command{Action: space.Create, Kind: in.RoomType})
	if errors.Is(err, space.ErrExists) || errors.Is(err, space.ErrClosed) {
		return &msg.SCCreateRoom{Code: msg.SCCreateRoom_ErrAlreadyInRoom}, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg.SCCreateRoom{Code: msg.SCCreateRoom_Succeeded, Room: room(v)}, nil
}

func (s *RoomService) InviteToJoinRoom(ctx context.Context, in *msg.CSInviteToJoinRoom) (*msg.SCInviteToJoinRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Invite, Target: in.UserId})
	out := &msg.SCInviteToJoinRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCInviteToJoinRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCInviteToJoinRoom_ErrNotInRoom
	case errors.Is(err, space.ErrForbidden):
		out.Code = msg.SCInviteToJoinRoom_ErrUnauthorized
	case errors.Is(err, space.ErrMember):
		out.Code = msg.SCInviteToJoinRoom_ErrUserAlreadyInRoom
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) AgreeToInviteJoinRoom(ctx context.Context, in *msg.CSAgreeToInviteJoinRoom) (*msg.SCAgreeToInviteJoinRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Accept, ID: in.RoomId})
	out := &msg.SCAgreeToInviteJoinRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCAgreeToInviteJoinRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCAgreeToInviteJoinRoom_ErrNotInRoom
	case errors.Is(err, space.ErrNoInvite):
		out.Code = msg.SCAgreeToInviteJoinRoom_ErrUserNotInvited
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) RequestToJoinRoom(ctx context.Context, in *msg.CSRequestToJoinRoom) (*msg.SCRequestToJoinRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Request, ID: in.RoomId})
	out := &msg.SCRequestToJoinRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCRequestToJoinRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCRequestToJoinRoom_ErrRoomNotFound
	case errors.Is(err, space.ErrMember):
		out.Code = msg.SCRequestToJoinRoom_ErrAlreadyInRoom
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) ApproveRequestToJoinRoom(ctx context.Context, in *msg.CSApproveRequestToJoinRoom) (*msg.SCApproveRequestToJoinRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Approve, Target: in.UserId})
	out := &msg.SCApproveRequestToJoinRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCApproveRequestToJoinRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCApproveRequestToJoinRoom_ErrNotInRoom
	case errors.Is(err, space.ErrForbidden):
		out.Code = msg.SCApproveRequestToJoinRoom_ErrUnauthorized
	case errors.Is(err, space.ErrNoRequest):
		out.Code = msg.SCApproveRequestToJoinRoom_ErrUserNotRequested
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) KickUserFromRoom(ctx context.Context, in *msg.CSKickUserFromRoom) (*msg.SCKickUserFromRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Kick, Target: in.UserId})
	out := &msg.SCKickUserFromRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCKickUserFromRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCKickUserFromRoom_ErrNotInRoom
	case errors.Is(err, space.ErrForbidden):
		out.Code = msg.SCKickUserFromRoom_ErrUnauthorized
	case errors.Is(err, space.ErrOwner):
		out.Code = msg.SCKickUserFromRoom_ErrUnauthorized
	case errors.Is(err, space.ErrAbsent):
		out.Code = msg.SCKickUserFromRoom_ErrUserNotInRoom
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) LeaveRoom(ctx context.Context, in *msg.CSLeaveRoom) (*msg.SCLeaveRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Leave, ID: in.RoomId})
	out := &msg.SCLeaveRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCLeaveRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCLeaveRoom_ErrNotInRoom
	case errors.Is(err, space.ErrOwner):
		out.Code = msg.SCLeaveRoom_ErrIsCreator
	case errors.Is(err, space.ErrAbsent):
		out.Code = msg.SCLeaveRoom_ErrNotInRoom
	default:
		return nil, err
	}
	return out, nil
}

func (s *RoomService) CloseRoom(ctx context.Context, in *msg.CSCloseRoom) (*msg.SCCloseRoom, error) {
	_, err := s.uc.Execute(ctx, space.Command{Action: space.Close, ID: in.RoomId})
	out := &msg.SCCloseRoom{}
	switch {
	case err == nil:
		out.Code = msg.SCCloseRoom_Succeeded
	case errors.Is(err, space.ErrMissing) || errors.Is(err, space.ErrClosed):
		out.Code = msg.SCCloseRoom_ErrNotInRoom
	case errors.Is(err, space.ErrForbidden):
		out.Code = msg.SCCloseRoom_ErrUnauthorized
	default:
		return nil, err
	}
	return out, nil
}
