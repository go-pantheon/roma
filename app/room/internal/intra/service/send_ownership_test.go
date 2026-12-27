package service

import (
	"errors"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type captureRoomStream struct {
	*fragmentStream
	sendErr  error
	captured []*intra.TunnelResponse
}

func (s *captureRoomStream) Send(p *intra.TunnelResponse) error {
	if !p.GetEnvelope().GetBind() {
		// Retain the raw pointer without cloning to assert post-Send ownership.
		s.captured = append(s.captured, p)
		if s.sendErr != nil {
			return s.sendErr
		}
	}
	return s.fragmentStream.Send(p)
}

func expectedRoomDetailReply(t *testing.T, in *intra.TunnelRequest) *intra.TunnelResponse {
	t.Helper()
	data, err := proto.Marshal(&msg.SCRoomDetail{
		Room: &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: in.Obj}},
	})
	require.NoError(t, err)
	return &intra.TunnelResponse{
		Index:    in.Index,
		ConnId:   in.ConnId,
		Obj:      in.Obj,
		Mod:      in.Mod,
		Seq:      in.Seq,
		Data:     data,
		Envelope: ownership.Reply(in.Envelope),
	}
}

func expectedRoomRejectReply(t *testing.T, in *intra.TunnelRequest, reason string) *intra.TunnelResponse {
	t.Helper()
	data, err := proto.Marshal(&msg.SCServerUnexpectedErr{
		Mod: in.Mod,
		Seq: in.Seq,
		Msg: reason,
	})
	require.NoError(t, err)
	return &intra.TunnelResponse{
		Index:    in.Index,
		ConnId:   in.ConnId,
		Obj:      in.Obj,
		Mod:      int32(mod.ModuleID_System),
		Seq:      int32(seq.SystemSeq_ServerUnexpectedErr),
		Data:     data,
		Envelope: ownership.Reply(in.Envelope),
	}
}

func newBoundRoomStream(t *testing.T, sendErr error) (*roomStream, *captureRoomStream, *intra.TunnelRequest) {
	t.Helper()
	uc, drain := biz.NewRoomUseCase(frameRepo{}, frameNode{})
	t.Cleanup(drain)
	ctx := xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), gateMetadata("72")))
	b, err := uc.Bind(ctx, false, false)
	require.NoError(t, err)
	t.Cleanup(b.Close)

	parts := windowCommands(t, 1)
	stream := &captureRoomStream{
		fragmentStream: signedStream(t, parts),
		sendErr:        sendErr,
	}
	rs := &roomStream{
		TunnelService_TunnelServer: stream,
		binding:                    b,
		oid:                        72,
	}
	return rs, stream, parts[0]
}

func TestRoomSendOwnershipNormalReply(t *testing.T) {
	t.Parallel()
	sendErr := errors.New("room stream send failed")
	for _, tc := range []struct {
		name    string
		sendErr error
	}{
		{name: "ok"},
		{name: "send_error", sendErr: sendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := testTunnel(t, nil)
			parts := windowCommands(t, 1)
			stream := &captureRoomStream{
				fragmentStream: signedStream(t, parts),
				sendErr:        tc.sendErr,
			}
			err := svc.Tunnel(stream)
			if tc.sendErr != nil {
				require.ErrorIs(t, err, tc.sendErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, stream.captured, 1)
			require.True(t, proto.Equal(expectedRoomDetailReply(t, parts[0]), stream.captured[0]))
		})
	}
}

func TestRoomSendOwnershipReject(t *testing.T) {
	t.Parallel()
	sendErr := errors.New("room reject send failed")
	for _, tc := range []struct {
		name    string
		sendErr error
	}{
		{name: "ok"},
		{name: "send_error", sendErr: sendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rs, stream, req := newBoundRoomStream(t, tc.sendErr)
			err := rs.reject(req, "room_read_busy")
			if tc.sendErr != nil {
				require.ErrorIs(t, err, tc.sendErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, stream.captured, 1)
			require.True(t, proto.Equal(expectedRoomRejectReply(t, req, "room_read_busy"), stream.captured[0]))
		})
	}
}

func TestRoomSendOwnershipPreSendReject(t *testing.T) {
	t.Parallel()

	t.Run("binding_lost", func(t *testing.T) {
		t.Parallel()
		rs, stream, req := newBoundRoomStream(t, nil)
		rs.binding.Close()
		err := rs.reject(req, "room_read_busy")
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Empty(t, stream.captured)
	})

	t.Run("expired_request", func(t *testing.T) {
		t.Parallel()
		rs, stream, req := newBoundRoomStream(t, nil)
		req.Envelope.DeadlineMs = time.Now().Add(-time.Second).UnixMilli()
		err := rs.reject(req, "room_read_busy")
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.Empty(t, stream.captured)
	})

	t.Run("expired_stream_deadline", func(t *testing.T) {
		t.Parallel()
		rs, stream, req := newBoundRoomStream(t, nil)
		rs.deadline = time.Now().Add(-time.Second).UnixMilli()
		err := rs.reject(req, "room_read_busy")
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.Empty(t, stream.captured)
	})

	t.Run("invalid_response_type", func(t *testing.T) {
		t.Parallel()
		stream := &captureRoomStream{fragmentStream: &fragmentStream{}}
		require.Error(t, core.SendFunc(stream, nil))
		require.Empty(t, stream.captured)
	})
}
