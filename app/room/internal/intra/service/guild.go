package service

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	guildMod        = guild.ModuleID
	guildSeqCreate  = guild.SeqCreate
	guildSeqApply   = guild.SeqApply
	guildSeqApprove = guild.SeqApprove
	guildSeqDetail  = guild.SeqDetail
)

func validGuildSeq(seq int32) bool {
	return guild.ValidSeq(seq)
}

func guildOp(seq int32) string {
	switch seq {
	case guildSeqCreate, guild.SeqV2Create:
		return "guild_create"
	case guildSeqApply, guild.SeqV2Apply:
		return "guild_apply"
	case guildSeqApprove, guild.SeqV2Approve:
		return "guild_approve"
	case guildSeqDetail, guild.SeqV2Detail:
		return "guild_detail"
	case guild.SeqV2Reject:
		return "guild_reject"
	case guild.SeqV2Leave:
		return "guild_leave"
	case guild.SeqV2Kick:
		return "guild_kick"
	case guild.SeqV2SetRole:
		return "guild_set_role"
	case guild.SeqV2TransferLeader:
		return "guild_transfer_leader"
	case guild.SeqV2Search:
		return "guild_search"
	case guild.SeqV2PostMessage:
		return "guild_post_message"
	case guild.SeqV2ListMessages:
		return "guild_list_messages"
	case guild.SeqV2Dissolve:
		return "guild_dissolve"
	default:
		return sli.OpOther
	}
}

func validGuildHello(in *intrav1.TunnelRequest, uid, oid int64) bool {
	e := in.GetEnvelope()
	return in != nil && in.Obj == oid && in.Mod == guildMod && validGuildSeq(in.Seq) &&
		in.DataVersion == 0 && len(in.Data) == 0 &&
		in.FragId == 0 && in.FragCount == 0 && in.FragIndex == 0 &&
		e.GetSession() != "" && len(e.GetSession()) <= 128 &&
		proto.Equal(e, ownership.Binding(uid, e.Session, ownership.Token{}))
}

func guildBindError(err error) error {
	switch {
	case errors.Is(err, guild.ErrDependencyUnavailable):
		return status.Error(codes.FailedPrecondition, "guild dependency unavailable")
	case errors.Is(err, ownership.ErrMissing):
		return status.Error(codes.NotFound, "guild missing")
	case errors.Is(err, ownership.ErrClosed):
		return status.Error(codes.FailedPrecondition, "guild closed")
	case errors.Is(err, actor.ErrBusy):
		return status.Error(codes.ResourceExhausted, "guild busy")
	default:
		return status.Error(codes.Unavailable, "guild unavailable")
	}
}

func guildExecuteError(err error) error {
	switch {
	case errors.Is(err, ownership.ErrMissing):
		return status.Error(codes.NotFound, "guild missing")
	case errors.Is(err, actor.ErrBusy):
		return status.Error(codes.ResourceExhausted, "guild busy")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "guild command expired")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "guild command canceled")
	default:
		return status.Error(codes.Unavailable, "guild unavailable")
	}
}

func (s *TunnelService) tunnelGuild(
	ctx context.Context,
	stream intrav1.TunnelService_TunnelServer,
	hello *intrav1.TunnelRequest,
	uid, oid, sid int64,
	bindStart time.Time,
) error {
	if s.gr == nil {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.FailedPrecondition, "guild disabled")
	}
	if sid <= 0 {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "guild tunnel requires positive SID")
	}
	if !validGuildHello(hello, uid, oid) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "invalid guild bind")
	}
	if hello.Seq == guild.SeqV2Search {
		return s.serveGuildSearch(ctx, stream, hello, uid, oid, bindStart)
	}
	b, err := s.gr.Bind(ctx, oid, uid, sid, guild.IsCreateSeq(hello.Seq))
	reply := &intrav1.TunnelResponse{
		Obj:      oid,
		Mod:      hello.Mod,
		Seq:      hello.Seq,
		Envelope: ownership.Binding(uid, hello.Envelope.Session, ownership.Token{}),
	}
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
		berr := guildBindError(err)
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
		return status.Error(codes.Unavailable, "guild binding expired")
	}
	reply.Envelope = ownership.Binding(uid, hello.Envelope.Session, b.Token())
	if err := stream.Send(reply); err != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return err
	}
	s.metric().RecordOK(sli.OpBind, time.Since(bindStart))
	session := guildStream{
		TunnelService_TunnelServer: stream,
		binding:                    b,
		identity:                   reply.Envelope,
		oid:                        oid,
		firstSeq:                   hello.Seq,
	}
	return s.serveGuild(ctx, &session)
}

type guildStream struct {
	intrav1.TunnelService_TunnelServer
	binding  *guild.Binding
	identity *bindingv1.Envelope
	oid      int64
	firstSeq int32
}

func (s *guildStream) receive() (*intrav1.TunnelRequest, error) {
	in, err := s.Recv()
	if err != nil {
		return nil, err
	}
	if !s.binding.Valid() {
		return nil, status.Error(codes.Unavailable, "guild binding lost")
	}
	if in == nil || in.Obj != s.oid || in.Mod != guildMod || !validGuildSeq(in.Seq) ||
		(s.firstSeq != 0 && in.Seq != s.firstSeq) || in.DataVersion != 0 ||
		in.FragId != 0 || in.FragCount != 0 || in.FragIndex != 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid guild request")
	}
	if len(in.Data) > maxRoomRequestBytes {
		return nil, status.Error(codes.ResourceExhausted, "guild request exceeds limits")
	}
	if err := s.binding.Window().Accept(in, s.identity); err != nil {
		switch {
		case errors.Is(err, ownership.ErrDuplicate):
			return nil, status.Error(codes.AlreadyExists, "duplicate guild command")
		case errors.Is(err, ownership.ErrWindowFull):
			return nil, status.Error(codes.ResourceExhausted, "guild command window full")
		default:
			return nil, status.Error(codes.InvalidArgument, "invalid guild envelope")
		}
	}
	s.firstSeq = 0
	return in, nil
}

func (s *TunnelService) serveGuild(ctx context.Context, stream *guildStream) error {
	for {
		recvStart := time.Now()
		in, err := stream.receive()
		if errors.Is(err, io.EOF) {
			s.metric().RecordRoomStreamClose(sli.StageFirstFrame, sli.CloseEOF)
			return nil
		}
		if err != nil {
			if !admission.IsAdmissionRejected(err) && !admission.IsAdmissionClosed(err) {
				s.recordGuildReceiveError(err, time.Since(recvStart))
			}
			return err
		}
		if err := s.executeGuild(ctx, stream, in); err != nil {
			return err
		}
	}
}

func (s *TunnelService) recordGuildReceiveError(err error, d time.Duration) {
	switch status.Code(err) {
	case codes.AlreadyExists:
		s.metric().RecordRejected(sli.OpOther, sli.ReasonDuplicate, d)
	case codes.ResourceExhausted:
		if status.Convert(err).Message() == "guild command window full" {
			s.metric().RecordRejected(sli.OpOther, sli.ReasonCommandWindowFull, d)
		} else {
			s.metric().RecordRejected(sli.OpOther, sli.ReasonRequestTooLarge, d)
		}
	case codes.InvalidArgument:
		s.metric().RecordRejected(sli.OpOther, sli.ReasonInvalidArgument, d)
	default:
		s.metric().RecordError(sli.OpOther, sli.ClassifyError(err), d)
		s.metric().RecordRoomStreamClose(sli.StageFirstFrame, sli.ClassifyStreamClose(err))
	}
}

func (s *TunnelService) executeGuild(ctx context.Context, stream *guildStream, in *intrav1.TunnelRequest) error {
	deadline := in.Envelope.DeadlineMs
	if time.Now().UnixMilli() >= deadline {
		s.metric().RecordError(sli.OpOther, sli.ErrorTimeout, 0)
		return status.Error(codes.DeadlineExceeded, "expired guild command")
	}
	start := time.Now()
	command, cancel := context.WithDeadline(ctx, time.UnixMilli(deadline))
	var data []byte
	err := xsync.Run(func() error {
		var execErr error
		data, execErr = stream.binding.Execute(command, in.Seq, in.Data)
		return execErr
	})
	cancel()
	if err != nil {
		execDur := time.Since(start)
		gerr := guildExecuteError(err)
		if errors.Is(err, ownership.ErrMissing) {
			s.metric().RecordRejected(sli.OpOther, sli.ReasonFencedOrRedirect, execDur)
			return gerr
		}
		if errors.Is(err, actor.ErrBusy) {
			s.metric().RecordRejected(sli.OpOther, sli.ReasonRoomBusy, execDur)
			return gerr
		}
		s.log.Error("guild request failed", "operation", guildOp(in.Seq), "kind", sli.ClassifyError(gerr))
		s.metric().RecordError(sli.OpOther, sli.ClassifyError(gerr), execDur)
		return gerr
	}
	if guild.IsV2Seq(in.Seq) {
		if len(data) == 0 || len(data) > maxRoomRequestBytes {
			execDur := time.Since(start)
			gerr := status.Error(codes.Internal, "invalid guild v2 response")
			s.log.Error("guild request failed", "operation", guildOp(in.Seq), "kind", sli.ErrorInternal)
			s.metric().RecordError(sli.OpOther, sli.ErrorInternal, execDur)
			return gerr
		}
	} else if len(data) < 2 || data[0] != 1 || (data[1] != 0 && len(data) != 2) {
		execDur := time.Since(start)
		gerr := status.Error(codes.Internal, "invalid guild response")
		s.log.Error("guild request failed", "operation", guildOp(in.Seq), "kind", sli.ErrorInternal)
		s.metric().RecordError(sli.OpOther, sli.ErrorInternal, execDur)
		return gerr
	}
	if !stream.binding.Valid() {
		s.metric().RecordError(sli.OpOther, sli.ErrorUnavailable, time.Since(start))
		return status.Error(codes.Unavailable, "guild binding lost")
	}
	resp := &intrav1.TunnelResponse{
		Index:       in.Index,
		ConnId:      in.ConnId,
		Obj:         in.Obj,
		Mod:         in.Mod,
		Seq:         in.Seq,
		DataVersion: 0,
		Data:        data,
		Envelope:    ownership.Reply(in.Envelope),
	}
	execDur := time.Since(start)
	if sendErr := stream.Send(resp); sendErr != nil {
		s.metric().RecordError(sli.OpOther, sli.ErrorUnavailable, execDur)
		return sendErr
	}
	s.metric().RecordOK(sli.OpOther, execDur)
	return nil
}

func (s *TunnelService) serveGuildSearch(
	ctx context.Context,
	stream intrav1.TunnelService_TunnelServer,
	hello *intrav1.TunnelRequest,
	uid, oid int64,
	bindStart time.Time,
) error {
	if oid != 1 {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "guild search requires obj 1")
	}
	identity := ownership.Binding(uid, hello.Envelope.Session, ownership.Token{})
	reply := &intrav1.TunnelResponse{
		Obj:      oid,
		Mod:      hello.Mod,
		Seq:      hello.Seq,
		Envelope: identity,
	}
	if err := stream.Send(reply); err != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return err
	}
	s.metric().RecordOK(sli.OpBind, time.Since(bindStart))
	for {
		in, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if in == nil || in.Obj != 1 || in.Mod != guildMod || in.Seq != guild.SeqV2Search ||
			in.DataVersion != 0 || in.FragId != 0 || in.FragCount != 0 || in.FragIndex != 0 {
			return status.Error(codes.InvalidArgument, "invalid guild search request")
		}
		if len(in.Data) > maxRoomRequestBytes {
			return status.Error(codes.ResourceExhausted, "guild search request exceeds limits")
		}
		deadline := in.GetEnvelope().GetDeadlineMs()
		if deadline <= time.Now().UnixMilli() {
			return status.Error(codes.DeadlineExceeded, "expired guild search")
		}
		cmdCtx, cancel := context.WithDeadline(ctx, time.UnixMilli(deadline))
		data, err := s.gr.SearchEncoded(cmdCtx, in.Data)
		cancel()
		if err != nil {
			return guildExecuteError(err)
		}
		resp := &intrav1.TunnelResponse{
			Index:       in.Index,
			ConnId:      in.ConnId,
			Obj:         in.Obj,
			Mod:         in.Mod,
			Seq:         in.Seq,
			DataVersion: 0,
			Data:        data,
			Envelope:    ownership.Reply(in.Envelope),
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}
