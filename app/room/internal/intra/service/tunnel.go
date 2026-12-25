package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/app/room/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/gen/app/room/handler"
	"github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/universe/middleware/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type TunnelService struct {
	intrav1.UnimplementedTunnelServiceServer

	log *slog.Logger
	svc *service.RoomServices
}

func NewTunnelService(logger *slog.Logger, svc *service.RoomServices) intrav1.TunnelServiceServer {
	return &TunnelService{
		log: logger.With("module", "room/intra/tunnel"),
		svc: svc,
	}
}

func (s *TunnelService) Tunnel(stream intrav1.TunnelService_TunnelServer) error {
	ctx := xcontext.TransferToServerContext(stream.Context())
	if !life.IsGateContext(ctx) {
		return status.Error(codes.PermissionDenied, "room tunnel requires Gate")
	}
	uid, oid := xcontext.UIDOrZero(ctx), xcontext.OIDOrZero(ctx)
	if uid <= 0 || oid <= 0 {
		return status.Error(codes.InvalidArgument, "room tunnel requires positive UID and OID")
	}

	for {
		in, err := receiveRequest(stream, oid)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		start := time.Now()
		logging.Req(ctx, s.log, in, logging.DefaultFilter)
		out, err := s.handle(ctx, oid, in)
		if err != nil {
			return err
		}
		if resp, ok := out.(*intrav1.TunnelResponse); ok {
			resp.ConnId = in.ConnId
		}
		// SendFunc returns the response to the pool, so finish reading it here.
		logging.Resp(ctx, s.log, uid, out, time.Since(start), logging.DefaultFilter)
		if err := core.SendFunc(stream, out); err != nil {
			return err
		}
	}
}

const (
	maxRoomFragments    = 256
	maxRoomRequestBytes = 4 << 20
)

// Read one logical request at a time. Only the current stream owns the partial body.
func receiveRequest(stream intrav1.TunnelService_TunnelServer, oid int64) (*intrav1.TunnelRequest, error) {
	first, err := stream.Recv()
	if err != nil {
		return nil, err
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
	if first.FragCount < 2 || first.Obj != oid || len(first.Data) == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid first room fragment")
	}
	for i := int32(1); i < first.FragCount; i++ {
		next, err := stream.Recv()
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

	s.log.ErrorContext(ctx, "room request failed", "index", in.Index, "mod", in.Mod, "seq", in.Seq, "oid", oid, "error", err)
	return handler.TakeProtoRoomTunnelResponse(
		in.Index,
		int32(climod.ModuleID_System),
		int32(cliseq.SystemSeq_ServerUnexpectedErr),
		in.Obj,
		&climsg.SCServerUnexpectedErr{Mod: in.Mod, Seq: in.Seq},
	)
}
