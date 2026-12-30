package service

import (
	"errors"
	"io"
	"log/slog"
	"math"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/gen/app/player/handler"
	"github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/universe/middleware/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type TunnelService struct {
	intrav1.UnimplementedTunnelServiceServer

	log *slog.Logger
	mgr *core.Manager
	svc *service.PlayerServices
	sli *sli.Recorder
	sid startup.ServerID
}

func NewTunnelService(logger *slog.Logger, mgr *core.Manager, svc *service.PlayerServices) intrav1.TunnelServiceServer {
	sid := startup.ServerID(startup.DefaultServerID)
	if mgr != nil {
		sid = mgr.ServerID()
	}
	return NewTunnelServiceWithSID(logger, mgr, svc, sid)
}

func NewTunnelServiceWithSID(logger *slog.Logger, mgr *core.Manager, svc *service.PlayerServices, sid startup.ServerID) intrav1.TunnelServiceServer {
	if !sid.Valid() {
		panic("player intra tunnel: invalid server id")
	}
	if mgr != nil && mgr.ServerID() != sid {
		panic("player intra tunnel: server id mismatch with manager")
	}
	return &TunnelService{
		log: logger.With("module", "player/intra/tunnel"),
		mgr: mgr,
		svc: svc,
		sli: sli.DefaultPlayer(),
		sid: sid,
	}
}

func (s *TunnelService) serverID() int64 {
	if s.sid.Valid() {
		return s.sid.Int64()
	}
	if s.mgr != nil {
		return s.mgr.ServerID().Int64()
	}
	return startup.DefaultServerID
}

func (s *TunnelService) metric() *sli.Recorder {
	if s.sli != nil {
		return s.sli
	}
	return sli.DefaultPlayer()
}

func (s *TunnelService) Tunnel(stream intrav1.TunnelService_TunnelServer) error {
	bindStart := time.Now()
	ctx := xcontext.TransferToServerContext(stream.Context())
	if !life.IsGateContext(ctx) || xcontext.Color(ctx) != profile.Color() {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "invalid player gate identity")
	}
	if handled, err := ownership.TunnelProbe(stream); handled {
		return err
	}
	sid, err := ownership.ParseIncomingSID(stream.Context())
	if err != nil || sid != s.serverID() {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "invalid player server identity")
	}
	uid := xcontext.UIDOrZero(ctx)
	if uid <= 0 || uid != xcontext.OIDOrZero(ctx) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "invalid player gate identity")
	}
	hello, err := stream.Recv()
	if err != nil {
		if !errors.Is(err, io.EOF) && !admission.IsAdmissionRejected(err) && !admission.IsAdmissionClosed(err) {
			s.metric().RecordError(sli.OpBind, sli.ClassifyError(err), time.Since(bindStart))
		}
		return err
	}
	e := hello.GetEnvelope()
	if !validPlayerBindHello(hello, uid) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.InvalidArgument, "invalid player bind")
	}
	out := make(chan xnet.TunnelMessage, constants.WorkerReplySize)
	reply := core.NewResponser(func(msg xnet.TunnelMessage) error {
		select {
		case out <- msg:
			return nil
		default:
			return status.Error(codes.ResourceExhausted, "player reply queue full")
		}
	})
	session, err := s.mgr.Connect(ctx, uid, reply)
	if errors.Is(err, ownership.ErrWrongServer) && !errors.Is(err, ownership.ErrUnknown) {
		s.metric().RecordRejected(sli.OpBind, sli.ReasonInvalidArgument, time.Since(bindStart))
		return status.Error(codes.PermissionDenied, "player server id mismatch")
	}
	var owner *ownership.OwnedError
	if errors.As(err, &owner) {
		redirect := ownership.Binding(uid, e.Session, ownership.Token{})
		redirect.RedirectBoot = owner.BootID
		if sendErr := stream.Send(&intrav1.TunnelResponse{Obj: uid, Envelope: redirect}); sendErr != nil {
			s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
			return sendErr
		}
		s.metric().RecordRejected(sli.OpBind, sli.ReasonFencedOrRedirect, time.Since(bindStart))
		return nil
	}
	if err != nil {
		s.metric().RecordError(sli.OpBind, sli.ClassifyError(err), time.Since(bindStart))
		return err
	}
	defer session.Close()
	binding := ownership.Binding(uid, e.Session, session.Token())
	if !session.Valid() || ctx.Err() != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return ownership.ErrFenced
	}
	if err := stream.Send(&intrav1.TunnelResponse{Obj: uid, Envelope: binding}); err != nil {
		s.metric().RecordError(sli.OpBind, sli.ErrorUnavailable, time.Since(bindStart))
		return err
	}
	s.metric().RecordOK(sli.OpBind, time.Since(bindStart))
	return s.run(stream, session, binding, out)
}

func validPlayerBindHello(hello *intrav1.TunnelRequest, uid int64) bool {
	e := hello.GetEnvelope()
	return e.GetBind() && e.Uid == uid && hello.Obj == uid && len(hello.Data) == 0 &&
		e.Session != "" && len(e.Session) <= 128 &&
		ownership.TokenOf(e) == (ownership.Token{}) && e.RedirectBoot == "" &&
		e.CommandId == "" && len(e.Digest) == 0 && e.DeadlineMs == 0
}

type frame struct {
	in  *intrav1.TunnelRequest
	err error
}

// Recv may block until gRPC cancels the stream on handler return. Only this
// reader touches Recv and only the handler writes to the stream.
func receive(stream intrav1.TunnelService_TunnelServer, session *life.Session, frames chan<- frame, next <-chan struct{}) {
	for {
		in, err := stream.Recv()
		select {
		case <-session.Done():
			return
		case frames <- frame{in, err}:
		}
		if err != nil {
			return
		}
		// Keep the admitted frame in flight through dispatch and reply flushing.
		select {
		case <-session.Done():
			return
		case <-next:
		}
	}
}

func (s *TunnelService) run(stream intrav1.TunnelService_TunnelServer, session *life.Session, binding *bindingv1.Envelope, out <-chan xnet.TunnelMessage) error {
	var pushes pushSequence
	frames := make(chan frame)
	next := make(chan struct{}, 1)
	go receive(stream, session, frames, next)
	for {
		select {
		case <-session.Done():
			return ownership.ErrFenced
		case <-stream.Context().Done():
			return stream.Context().Err()
		case msg := <-out:
			if err := pushes.send(stream, session, binding, msg); err != nil {
				return err
			}
		case frame := <-frames:
			if errors.Is(frame.err, io.EOF) {
				return nil
			}
			if frame.err != nil {
				return frame.err
			}
			if err := s.dispatch(session, binding, frame.in); err != nil {
				return err
			}
			// Flush the command's responses before a possible client half-close.
			for len(out) > 0 {
				if err := pushes.send(stream, session, binding, <-out); err != nil {
					return err
				}
			}
			next <- struct{}{}
		}
	}
}

// Each binding has one writer. Requests keep the client index. Only
// unsolicited frames consume a positive, stream-local sequence number.
type pushSequence int32

func (seq *pushSequence) number(resp *intrav1.TunnelResponse) error {
	if resp.Envelope.CommandId != "" {
		return nil
	}
	if *seq == math.MaxInt32 {
		return ownership.ErrEnvelope
	}
	*seq++
	resp.Index = int32(*seq)
	return nil
}

func (seq *pushSequence) send(stream intrav1.TunnelService_TunnelServer, session *life.Session, binding *bindingv1.Envelope, msg xnet.TunnelMessage) error {
	resp, ok := msg.(*intrav1.TunnelResponse)
	if !ok || resp.Obj != binding.Uid {
		return ownership.ErrEnvelope
	}
	if resp.Envelope == nil {
		resp.Envelope = ownership.Reply(binding)
	}
	if resp.Envelope.Session != binding.Session || resp.Envelope.Uid != binding.Uid || ownership.TokenOf(resp.Envelope) != session.Token() {
		return ownership.ErrEnvelope
	}
	if !session.Valid() {
		return ownership.ErrFenced
	}
	if err := seq.number(resp); err != nil {
		return err
	}
	return core.SendFunc(stream, resp)
}

func (s *TunnelService) dispatch(session *life.Session, binding *bindingv1.Envelope, in *intrav1.TunnelRequest) error {
	start := time.Now()
	op := sli.OpOther
	if in != nil {
		op = sli.PlayerOp(in.Mod)
	}
	if in.GetObj() != binding.Uid {
		s.metric().RecordRejected(op, sli.ReasonInvalidArgument, time.Since(start))
		return ownership.ErrEnvelope
	}
	handled := false
	err := session.Call(func(c life.Context, window *ownership.Window) error {
		if err := window.Accept(in, binding); err != nil {
			return err
		}
		handled = true
		return s.handle(c.(core.Context), in)
	})
	if errors.Is(err, ownership.ErrDuplicate) {
		s.metric().RecordRejected(op, sli.ReasonDuplicate, time.Since(start))
		return nil
	}
	if err != nil && !handled {
		switch {
		case errors.Is(err, ownership.ErrWindowFull):
			s.metric().RecordRejected(op, sli.ReasonWindowFull, time.Since(start))
		case errors.Is(err, ownership.ErrEnvelope):
			s.metric().RecordRejected(op, sli.ReasonInvalidArgument, time.Since(start))
		default:
			s.metric().RecordError(op, sli.ClassifyError(err), time.Since(start))
		}
	}
	return err
}

// handle measures per-request in-process duration from PlayerHandle entry through
// async reply enqueue (wctx.Reply). Subsequent gRPC stream flush failures in run()
// do not retroactively alter the recorded request outcome.
func (s *TunnelService) handle(wctx core.Context, in *intrav1.TunnelRequest) error {
	logging.Req(wctx, s.log, in, logging.DefaultFilter)

	st := time.Now()
	op := sli.PlayerOp(in.Mod)

	out, err := handler.PlayerHandle(wctx, s.svc, in)
	if err != nil {
		s.metric().RecordError(op, sli.ClassifyError(err), time.Since(st))
		return err
	}

	fallbackErr := false
	if out == nil {
		fallbackErr = true
		out, err = s.handleError(in)
		if err != nil {
			s.metric().RecordError(op, sli.ErrorInternal, time.Since(st))
			return err
		}
	}

	logging.Resp(wctx, s.log, wctx.UID(), out, time.Since(st), logging.DefaultFilter)

	resp, ok := out.(*intrav1.TunnelResponse)
	if !ok {
		s.metric().RecordError(op, sli.ErrorInternal, time.Since(st))
		return ownership.ErrEnvelope
	}
	resp.Envelope = ownership.Reply(in.Envelope)
	replyErr := wctx.Reply(resp)
	dur := time.Since(st)
	if replyErr != nil {
		if status.Code(replyErr) == codes.ResourceExhausted {
			s.metric().RecordRejected(op, sli.ReasonReplyQueueFull, dur)
		} else {
			s.metric().RecordError(op, sli.ClassifyError(replyErr), dur)
		}
		return replyErr
	}
	if fallbackErr {
		s.metric().RecordError(op, sli.ErrorInternal, dur)
		return nil
	}
	s.metric().RecordOK(op, dur)
	return nil
}

func (s *TunnelService) handleError(in *intrav1.TunnelRequest) (xnet.TunnelMessage, error) {
	return handler.TakeProtoPlayerTunnelResponse(
		in.Index,
		int32(climod.ModuleID_System),
		int32(cliseq.SystemSeq_ServerUnexpectedErr),
		in.Obj,
		&climsg.SCServerUnexpectedErr{
			Mod: in.Mod,
			Seq: in.Seq,
		},
	)
}
