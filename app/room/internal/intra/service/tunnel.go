package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/gen/app/room/handler"
	"github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/universe/middleware/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type TunnelService struct {
	intrav1.UnimplementedTunnelServiceServer

	log *slog.Logger
	svc *service.RoomServices
	uc  *biz.RoomUseCase
}

func NewTunnelService(logger *slog.Logger, svc *service.RoomServices, uc *biz.RoomUseCase) intrav1.TunnelServiceServer {
	return &TunnelService{
		log: logger.With("module", "room/intra/tunnel"),
		svc: svc, uc: uc,
	}
}

func (s *TunnelService) Tunnel(stream intrav1.TunnelService_TunnelServer) error {
	ctx := xcontext.TransferToServerContext(stream.Context())
	if !life.IsGateContext(ctx) {
		return status.Error(codes.PermissionDenied, "room tunnel requires Gate")
	}
	if color := xcontext.Color(ctx); color == "" || color != profile.Color() {
		return status.Error(codes.PermissionDenied, "invalid room tunnel color")
	}
	if handled, err := ownership.TunnelProbe(stream); handled {
		return err
	}
	uid, oid := xcontext.UIDOrZero(ctx), xcontext.OIDOrZero(ctx)
	if uid <= 0 || oid <= 0 {
		return status.Error(codes.InvalidArgument, "room tunnel requires positive UID and OID")
	}

	hello, err := stream.Recv()
	if err != nil {
		return err
	}
	if !validHello(hello, uid, oid) {
		return status.Error(codes.InvalidArgument, "invalid room bind")
	}
	list := hello.Seq == int32(cliseq.RoomSeq_RoomList)
	b, err := s.uc.Bind(ctx, list, hello.Seq == int32(cliseq.RoomSeq_CreateRoom))
	reply := &intrav1.TunnelResponse{Obj: oid, Mod: hello.Mod, Seq: hello.Seq, Envelope: ownership.Binding(uid, hello.Envelope.Session, ownership.Token{})}
	if err != nil {
		var owner *ownership.OwnedError
		if errors.As(err, &owner) {
			reply.Envelope.RedirectBoot = owner.BootID
			return stream.Send(reply)
		}
		return bindError(err)
	}
	defer b.Close()
	if !b.Valid() || ctx.Err() != nil {
		return status.Error(codes.Unavailable, "room binding expired")
	}
	reply.Envelope = ownership.Binding(uid, hello.Envelope.Session, b.Token())
	if err := stream.Send(reply); err != nil {
		return err
	}
	session := roomStream{TunnelService_TunnelServer: stream, binding: b, identity: reply.Envelope, oid: oid, firstSeq: hello.Seq, list: list}
	return s.serve(b.Context(ctx), &session)
}

func validHello(in *intrav1.TunnelRequest, uid, oid int64) bool {
	e := in.GetEnvelope()
	return in != nil && in.Obj == oid && in.Mod == int32(climod.ModuleID_Room) && validOperation(in.Seq) &&
		(in.Seq != int32(cliseq.RoomSeq_RoomList) || oid == 1) &&
		len(in.Data) == 0 && in.FragId == 0 && in.FragCount == 0 && in.FragIndex == 0 &&
		e.GetSession() != "" && len(e.GetSession()) <= 128 && proto.Equal(e, ownership.Binding(uid, e.Session, ownership.Token{}))
}

func validOperation(seq int32) bool {
	switch cliseq.RoomSeq(seq) {
	case cliseq.RoomSeq_RoomList, cliseq.RoomSeq_RoomDetail, cliseq.RoomSeq_CreateRoom,
		cliseq.RoomSeq_InviteToJoinRoom, cliseq.RoomSeq_AgreeToInviteJoinRoom, cliseq.RoomSeq_RequestToJoinRoom,
		cliseq.RoomSeq_ApproveRequestToJoinRoom, cliseq.RoomSeq_KickUserFromRoom, cliseq.RoomSeq_CloseRoom, cliseq.RoomSeq_LeaveRoom:
		return true
	default:
		return false
	}
}

func bindError(err error) error {
	switch {
	case errors.Is(err, ownership.ErrMissing):
		return status.Error(codes.NotFound, "room not found")
	case errors.Is(err, ownership.ErrClosed):
		return status.Error(codes.FailedPrecondition, "room closed")
	case errors.Is(err, actor.ErrBusy):
		return status.Error(codes.ResourceExhausted, "room busy")
	default:
		return status.Error(codes.Unavailable, "room unavailable")
	}
}

type roomStream struct {
	intrav1.TunnelService_TunnelServer
	binding  *biz.Binding
	identity *bindingv1.Envelope
	oid      int64
	firstSeq int32
	list     bool
	deadline int64
}

func (s *roomStream) receive(start bool) (*intrav1.TunnelRequest, error) {
	in, err := s.Recv()
	if err != nil {
		return nil, err
	}
	if !s.binding.Valid() {
		return nil, status.Error(codes.Unavailable, "room binding lost")
	}
	if in == nil || in.Obj != s.oid || in.Mod != int32(climod.ModuleID_Room) || !validOperation(in.Seq) ||
		(in.Seq == int32(cliseq.RoomSeq_RoomList)) != s.list || s.firstSeq != 0 && in.Seq != s.firstSeq {
		return nil, status.Error(codes.InvalidArgument, "request outside room binding")
	}
	plain := start && !s.list && in.FragId == 0 && in.FragCount == 0 && in.FragIndex == 0 && len(in.Data) <= maxRoomRequestBytes
	window := s.binding.Window()
	if s.list {
		err = window.Accept(in, s.identity)
	} else {
		err = window.AcceptRoom(in, s.identity, plain && in.Seq == int32(cliseq.RoomSeq_RoomDetail))
	}
	if err != nil {
		switch {
		case errors.Is(err, ownership.ErrDuplicate):
			return nil, status.Error(codes.AlreadyExists, "duplicate room command")
		case errors.Is(err, ownership.ErrWindowFull), errors.Is(err, ownership.ErrReadWindowFull):
			if plain {
				s.firstSeq = 0
				return in, err
			}
			return nil, status.Error(codes.ResourceExhausted, "room command window full")
		default:
			return nil, status.Error(codes.InvalidArgument, "invalid room envelope")
		}
	}
	s.firstSeq = 0
	if s.deadline == 0 || in.Envelope.DeadlineMs < s.deadline {
		s.deadline = in.Envelope.DeadlineMs
	}
	return in, nil
}

func (s *roomStream) rejectFull(in *intrav1.TunnelRequest) error {
	return s.reject(in, "room_command_window_full")
}

func (s *roomStream) reject(in *intrav1.TunnelRequest, reason string) error {
	resp, err := handler.TakeProtoRoomTunnelResponse(in.Index, int32(climod.ModuleID_System),
		int32(cliseq.SystemSeq_ServerUnexpectedErr), in.Obj,
		&climsg.SCServerUnexpectedErr{Mod: in.Mod, Seq: in.Seq, Msg: reason})
	if err != nil {
		return err
	}
	defer handler.PutRoomTunnelResponse(resp)
	resp.ConnId = in.ConnId
	resp.Envelope = ownership.Reply(in.Envelope)
	if !s.binding.Valid() {
		return status.Error(codes.Unavailable, "room binding lost")
	}
	if now := time.Now().UnixMilli(); now >= in.Envelope.DeadlineMs || s.deadline != 0 && now >= s.deadline {
		return status.Error(codes.DeadlineExceeded, "expired room command")
	}
	return s.Send(resp)
}

func (s *TunnelService) serve(ctx context.Context, stream *roomStream) error {
	for {
		stream.deadline = 0
		in, err := receiveRequest(stream)
		if in != nil && errors.Is(err, ownership.ErrReadWindowFull) {
			if err := stream.reject(in, "room_read_window_full"); err != nil {
				return err
			}
			continue
		}
		if in != nil && errors.Is(err, ownership.ErrWindowFull) {
			if err := stream.rejectFull(in); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.execute(ctx, stream, in); err != nil {
			return err
		}
	}
}

func (s *TunnelService) execute(ctx context.Context, stream *roomStream, in *intrav1.TunnelRequest) error {
	if time.Now().UnixMilli() >= stream.deadline {
		return status.Error(codes.DeadlineExceeded, "expired room command")
	}
	start := time.Now()
	logging.Req(ctx, s.log, in, logging.DefaultFilter)
	command, cancel := context.WithDeadline(ctx, time.UnixMilli(stream.deadline))
	out, err := s.handle(command, stream.oid, in)
	cancel()
	if errors.Is(err, space.ErrReadBusy) {
		return stream.reject(in, "room_read_busy")
	}
	if err != nil {
		return err
	}
	resp, ok := out.(*intrav1.TunnelResponse)
	if !ok {
		return status.Error(codes.Internal, "invalid room response")
	}
	if !stream.binding.Valid() {
		handler.PutRoomTunnelResponse(resp)
		return status.Error(codes.Unavailable, "room binding lost")
	}
	resp.ConnId = in.ConnId
	resp.Envelope = ownership.Reply(in.Envelope)
	logging.Resp(ctx, s.log, stream.identity.Uid, out, time.Since(start), logging.DefaultFilter)
	return core.SendFunc(stream, out)
}

const (
	maxRoomFragments    = 256
	maxRoomRequestBytes = 4 << 20
)

// Read one logical request at a time. Only the current stream owns the partial body.
func receiveRequest(stream *roomStream) (*intrav1.TunnelRequest, error) {
	first, err := stream.receive(true)
	if err != nil {
		return first, err
	}
	if first == nil || first.FragIndex != 0 || (first.FragId == 0 && first.FragCount != 0) {
		return nil, status.Error(codes.InvalidArgument, "invalid initial room packet")
	}
	if len(first.Data) > maxRoomRequestBytes || first.FragCount > maxRoomFragments {
		return nil, status.Error(codes.ResourceExhausted, "room request exceeds limits")
	}
	if first.FragId == 0 {
		return first, nil
	}
	if first.FragCount < 2 || len(first.Data) == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid first room fragment")
	}
	for i := int32(1); i < first.FragCount; i++ {
		next, err := stream.receive(false)
		if errors.Is(err, io.EOF) {
			return nil, status.Error(codes.InvalidArgument, "incomplete room request")
		}
		if err != nil {
			return nil, err
		}
		if !matchesFragment(first, next, i) {
			return nil, status.Error(codes.InvalidArgument, "unexpected room fragment")
		}
		if len(next.Data) > maxRoomRequestBytes-len(first.Data) {
			return nil, status.Error(codes.ResourceExhausted, "room request too large")
		}
		first.Data = append(first.Data, next.Data...)
	}
	first.FragId, first.FragCount = 0, 0
	return first, nil
}

func matchesFragment(first, next *intrav1.TunnelRequest, i int32) bool {
	// Mercury advances the session index per packet. Janus forwards it unchanged.
	return next != nil && next.FragIndex == i && next.Index == first.Index+i &&
		next.FragId == first.FragId && next.FragCount == first.FragCount &&
		next.ConnId == first.ConnId && next.Obj == first.Obj && next.Mod == first.Mod &&
		next.Seq == first.Seq && next.DataVersion == first.DataVersion && len(next.Data) > 0
}

func (s *TunnelService) handle(ctx context.Context, oid int64, in *intrav1.TunnelRequest) (xnet.TunnelMessage, error) {
	var out xnet.TunnelMessage
	err := xsync.Run(func() error {
		if in.Obj != oid {
			return status.Errorf(codes.InvalidArgument, "room obj=%d does not match oid=%d", in.Obj, oid)
		}
		var err error
		out, err = handler.RoomHandle(ctx, s.svc, in)
		return err
	})
	if err == nil && out != nil {
		return out, nil
	}
	if in.Seq == int32(cliseq.RoomSeq_RoomDetail) && errors.Is(err, space.ErrReadBusy) {
		return nil, space.ErrReadBusy
	}

	s.log.ErrorContext(ctx, "room request failed", "index", in.Index, "mod", in.Mod, "seq", in.Seq, "oid", oid, "error", err)
	return handler.TakeProtoRoomTunnelResponse(
		in.Index,
		int32(climod.ModuleID_System),
		int32(cliseq.SystemSeq_ServerUnexpectedErr),
		in.Obj,
		&climsg.SCServerUnexpectedErr{Mod: in.Mod, Seq: in.Seq},
	)
}
