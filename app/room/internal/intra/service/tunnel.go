package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/core"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/gen/app/room/handler"
	"github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/go-pantheon/roma/pkg/startup"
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
	gr  *guild.Runtime
	sli *sli.Recorder
	sid startup.ServerID

	guildMu      sync.RWMutex
	guildStreams map[int64]map[*guildStream]struct{}
}

func NewTunnelService(logger *slog.Logger, svc *service.RoomServices, uc *biz.RoomUseCase) intrav1.TunnelServiceServer {
	return NewGuildTunnelServiceWithSID(logger, svc, uc, nil, startup.ServerID(startup.DefaultServerID))
}

func NewTunnelServiceWithSID(logger *slog.Logger, svc *service.RoomServices, uc *biz.RoomUseCase, sid startup.ServerID) intrav1.TunnelServiceServer {
	return NewGuildTunnelServiceWithSID(logger, svc, uc, nil, sid)
}

func NewGuildTunnelService(logger *slog.Logger, svc *service.RoomServices, uc *biz.RoomUseCase, gr *guild.Runtime) intrav1.TunnelServiceServer {
	return NewGuildTunnelServiceWithSID(logger, svc, uc, gr, startup.ServerID(startup.DefaultServerID))
}

func NewGuildTunnelServiceWithSID(logger *slog.Logger, svc *service.RoomServices, uc *biz.RoomUseCase, gr *guild.Runtime, sid startup.ServerID) intrav1.TunnelServiceServer {
	if !sid.Valid() {
		panic("room intra tunnel: invalid server id")
	}
	s := &TunnelService{
		log: logger.With("module", "room/intra/tunnel"),
		svc: svc, uc: uc, gr: gr,
		sli:          sli.DefaultRoom(),
		sid:          sid,
		guildStreams: make(map[int64]map[*guildStream]struct{}),
	}
	if gr != nil {
		gr.SetDownlinkPublisher(s.guildDownlinkPublisher())
	}
	return s
}

func (s *TunnelService) serverID() int64 {
	if s.sid.Valid() {
		return s.sid.Int64()
	}
	return startup.DefaultServerID
}

func (s *TunnelService) metric() *sli.Recorder {
	if s.sli != nil {
		return s.sli
	}
	return sli.DefaultRoom()
}

func (s *TunnelService) Tunnel(stream intrav1.TunnelService_TunnelServer) error {
	bindStart := time.Now()
	ctx := xcontext.TransferToServerContext(stream.Context())
	if !life.IsGateContext(ctx) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "room tunnel requires Gate")
	}
	if color := xcontext.Color(ctx); color == "" || color != profile.Color() {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "invalid room tunnel color")
	}
	if handled, err := ownership.TunnelProbe(stream); handled {
		return err
	}
	sid, err := ownership.ParseIncomingSID(stream.Context())
	if err != nil {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "room tunnel requires positive SID")
	}
	uid, oid := xcontext.UIDOrZero(ctx), xcontext.OIDOrZero(ctx)
	if uid <= 0 || oid <= 0 {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "room tunnel requires positive UID and OID")
	}

	hello, err := stream.Recv()
	if err != nil {
		if !errors.Is(err, io.EOF) && !admission.IsAdmissionRejected(err) && !admission.IsAdmissionClosed(err) {
			s.metric().RecordError(sli.OpBind, sli.ClassifyError(err), time.Since(bindStart))
		}
		return err
	}
	if hello != nil && hello.Mod == guildMod {
		return s.tunnelGuild(ctx, stream, hello, uid, oid, sid, bindStart)
	}
	if sid != s.serverID() {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "room tunnel server id mismatch")
	}
	if !validHello(hello, uid, oid) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "invalid room bind")
	}
	list := hello.Seq == int32(cliseq.RoomSeq_RoomList)
	b, err := s.uc.Bind(ctx, list, hello.Seq == int32(cliseq.RoomSeq_CreateRoom))
	reply := &intrav1.TunnelResponse{Obj: oid, Mod: hello.Mod, Seq: hello.Seq, Envelope: ownership.Binding(uid, hello.Envelope.Session, ownership.Token{})}
	if err != nil {
		var owner *ownership.OwnedError
		if errors.As(err, &owner) {
			reply.Envelope.RedirectBoot = owner.BootID
			if sendErr := stream.Send(reply); sendErr != nil {
				s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
				return sendErr
			}
			s.metric().RecordRejected(sli.OpBind, sli.ReasonFencedOrRedirect, time.Since(bindStart))
			return nil
		}
		berr := bindError(err)
		switch {
		case errors.Is(err, actor.ErrBusy):
			s.metric().RecordRejected(sli.OpBind, sli.ReasonRoomBusy, time.Since(bindStart))
		case errors.Is(err, ownership.ErrMissing), errors.Is(err, ownership.ErrClosed):
			s.metric().RecordRejected(sli.OpBind, sli.ReasonFencedOrRedirect, time.Since(bindStart))
		default:
			s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		}
		return berr
	}
	defer b.Close()
	if !b.Valid() || ctx.Err() != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return status.Error(codes.Unavailable, "room binding expired")
	}
	reply.Envelope = ownership.Binding(uid, hello.Envelope.Session, b.Token())
	if err := stream.Send(reply); err != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return err
	}
	s.metric().RecordOK(sli.OpBind, time.Since(bindStart))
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
	resp.ConnId = in.ConnId
	resp.Envelope = ownership.Reply(in.Envelope)
	if !s.binding.Valid() {
		handler.PutRoomTunnelResponse(resp)
		return status.Error(codes.Unavailable, "room binding lost")
	}
	if now := time.Now().UnixMilli(); now >= in.Envelope.DeadlineMs || s.deadline != 0 && now >= s.deadline {
		handler.PutRoomTunnelResponse(resp)
		return status.Error(codes.DeadlineExceeded, "expired room command")
	}
	return s.Send(resp)
}

func (s *TunnelService) serve(ctx context.Context, stream *roomStream) error {
	for {
		stream.deadline = 0
		recvStart := time.Now()
		in, stage, eofInFrag, err := receiveRequest(stream)
		if in != nil && errors.Is(err, ownership.ErrReadWindowFull) {
			op := sli.RoomOp(in.Seq)
			if rejErr := stream.reject(in, "room_read_window_full"); rejErr != nil {
				s.metric().RecordError(op, sli.ClassifyError(rejErr), time.Since(recvStart))
				return rejErr
			}
			s.metric().RecordRejected(op, sli.ReasonReadWindowFull, time.Since(recvStart))
			continue
		}
		if in != nil && errors.Is(err, ownership.ErrWindowFull) {
			op := sli.RoomOp(in.Seq)
			if rejErr := stream.rejectFull(in); rejErr != nil {
				s.metric().RecordError(op, sli.ClassifyError(rejErr), time.Since(recvStart))
				return rejErr
			}
			s.metric().RecordRejected(op, sli.ReasonCommandWindowFull, time.Since(recvStart))
			continue
		}
		if errors.Is(err, io.EOF) {
			s.metric().RecordRoomStreamClose(sli.StageFirstFrame, sli.CloseEOF)
			return nil
		}
		if err != nil {
			if !admission.IsAdmissionRejected(err) && !admission.IsAdmissionClosed(err) {
				s.recordReceiveError(in, stage, eofInFrag, err, time.Since(recvStart))
			}
			return err
		}
		if err := s.execute(ctx, stream, in); err != nil {
			return err
		}
	}
}

func (s *TunnelService) recordReceiveError(in *intrav1.TunnelRequest, stage string, eofInFrag bool, err error, d time.Duration) {
	if eofInFrag {
		s.metric().RecordRoomStreamClose(sli.StageMidFragment, sli.CloseEOF)
	}
	op := sli.OpOther
	if in != nil {
		op = sli.RoomOp(in.Seq)
	}
	switch status.Code(err) {
	case codes.AlreadyExists:
		s.metric().RecordRejected(op, sli.ReasonDuplicate, d)
	case codes.ResourceExhausted:
		if status.Convert(err).Message() == "room command window full" {
			s.metric().RecordRejected(op, sli.ReasonCommandWindowFull, d)
		} else {
			s.metric().RecordRejected(op, sli.ReasonRequestTooLarge, d)
		}
	case codes.InvalidArgument:
		s.metric().RecordRejected(op, sli.ReasonInvalidArgument, d)
	default:
		s.metric().RecordError(op, sli.ClassifyError(err), d)
		if in == nil && stage != "" && !eofInFrag {
			s.metric().RecordRoomStreamClose(stage, sli.ClassifyStreamClose(err))
		}
	}
}

func (s *TunnelService) execute(ctx context.Context, stream *roomStream, in *intrav1.TunnelRequest) error {
	op := sli.RoomOp(in.Seq)
	if time.Now().UnixMilli() >= stream.deadline {
		s.metric().RecordError(op, sli.ErrorTimeout, 0)
		return status.Error(codes.DeadlineExceeded, "expired room command")
	}
	start := time.Now()
	logging.Req(ctx, s.log, in, logging.DefaultFilter)
	command, cancel := context.WithDeadline(ctx, time.UnixMilli(stream.deadline))
	out, handledErr, err := s.handle(command, stream.oid, in)
	cancel()
	if errors.Is(err, space.ErrReadBusy) {
		if rejErr := stream.reject(in, "room_read_busy"); rejErr != nil {
			s.metric().RecordError(op, sli.ClassifyError(rejErr), time.Since(start))
			return rejErr
		}
		s.metric().RecordRejected(op, sli.ReasonReadBusy, time.Since(start))
		return nil
	}
	if err != nil {
		s.metric().RecordError(op, sli.ClassifyError(err), time.Since(start))
		return err
	}
	resp, ok := out.(*intrav1.TunnelResponse)
	if !ok {
		s.metric().RecordError(op, sli.ErrorInternal, time.Since(start))
		return status.Error(codes.Internal, "invalid room response")
	}
	if !stream.binding.Valid() {
		handler.PutRoomTunnelResponse(resp)
		s.metric().RecordError(op, sli.ErrorUnavailable, time.Since(start))
		return status.Error(codes.Unavailable, "room binding lost")
	}
	resp.ConnId = in.ConnId
	resp.Envelope = ownership.Reply(in.Envelope)
	execDur := time.Since(start)
	logging.Resp(ctx, s.log, stream.identity.Uid, out, execDur, logging.DefaultFilter)
	if sendErr := core.SendFunc(stream, out); sendErr != nil {
		s.metric().RecordError(op, sli.ErrorUnavailable, execDur)
		return sendErr
	}
	if handledErr != nil {
		s.metric().RecordError(op, sli.ClassifyError(handledErr), execDur)
		return nil
	}
	s.metric().RecordOK(op, execDur)
	return nil
}

const (
	maxRoomFragments    = 256
	maxRoomRequestBytes = 4 << 20
)

// Read one logical request at a time. Only the current stream owns the partial body.
func receiveRequest(stream *roomStream) (*intrav1.TunnelRequest, string, bool, error) {
	first, err := stream.receive(true)
	if err != nil {
		return first, sli.StageFirstFrame, false, err
	}
	if first == nil || first.FragIndex != 0 || (first.FragId == 0 && first.FragCount != 0) {
		return nil, sli.StageFirstFrame, false, status.Error(codes.InvalidArgument, "invalid initial room packet")
	}
	if len(first.Data) > maxRoomRequestBytes || first.FragCount > maxRoomFragments {
		return nil, sli.StageFirstFrame, false, status.Error(codes.ResourceExhausted, "room request exceeds limits")
	}
	if first.FragId == 0 {
		return first, "", false, nil
	}
	if first.FragCount < 2 || len(first.Data) == 0 {
		return nil, sli.StageFirstFrame, false, status.Error(codes.InvalidArgument, "invalid first room fragment")
	}
	for i := int32(1); i < first.FragCount; i++ {
		next, err := stream.receive(false)
		if errors.Is(err, io.EOF) {
			return nil, sli.StageMidFragment, true, status.Error(codes.InvalidArgument, "incomplete room request")
		}
		if err != nil {
			return nil, sli.StageMidFragment, false, err
		}
		if !matchesFragment(first, next, i) {
			return nil, sli.StageMidFragment, false, status.Error(codes.InvalidArgument, "unexpected room fragment")
		}
		if len(next.Data) > maxRoomRequestBytes-len(first.Data) {
			return nil, sli.StageMidFragment, false, status.Error(codes.ResourceExhausted, "room request too large")
		}
		first.Data = append(first.Data, next.Data...)
	}
	first.FragId, first.FragCount = 0, 0
	return first, "", false, nil
}

func matchesFragment(first, next *intrav1.TunnelRequest, i int32) bool {
	// Mercury advances the session index per packet. Janus forwards it unchanged.
	return next != nil && next.FragIndex == i && next.Index == first.Index+i &&
		next.FragId == first.FragId && next.FragCount == first.FragCount &&
		next.ConnId == first.ConnId && next.Obj == first.Obj && next.Mod == first.Mod &&
		next.Seq == first.Seq && next.DataVersion == first.DataVersion && len(next.Data) > 0
}

func (s *TunnelService) handle(ctx context.Context, oid int64, in *intrav1.TunnelRequest) (xnet.TunnelMessage, error, error) {
	var out xnet.TunnelMessage
	err := xsync.Run(func() error {
		if in.Obj != oid {
			return status.Errorf(codes.InvalidArgument, "room obj=%d does not match oid=%d", in.Obj, oid)
		}
		var err error
		out, err = handler.RoomHandle(ctx, s.svc, in)
		return err
	})
	return s.handleResult(in, out, err)
}

func (s *TunnelService) handleResult(in *intrav1.TunnelRequest, out xnet.TunnelMessage, err error) (xnet.TunnelMessage, error, error) {
	if err == nil && out != nil {
		return out, nil, nil
	}
	if in.Seq == int32(cliseq.RoomSeq_RoomDetail) && errors.Is(err, space.ErrReadBusy) {
		return nil, nil, space.ErrReadBusy
	}

	handledErr := err
	if handledErr == nil {
		handledErr = status.Error(codes.Internal, "empty room response")
	}
	s.log.Error("room request failed", "operation", sli.RoomOp(in.Seq), "kind", sli.ClassifyError(handledErr))
	resp, respErr := handler.TakeProtoRoomTunnelResponse(
		in.Index,
		int32(climod.ModuleID_System),
		int32(cliseq.SystemSeq_ServerUnexpectedErr),
		in.Obj,
		&climsg.SCServerUnexpectedErr{Mod: in.Mod, Seq: in.Seq},
	)
	return resp, handledErr, respErr
}
