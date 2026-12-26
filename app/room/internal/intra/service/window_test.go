package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const windowSize = 8192

type windowHandler struct {
	detailServer
	calls int
}

func (h *windowHandler) RoomDetail(ctx context.Context, req *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	h.calls++
	return h.detailServer.RoomDetail(ctx, req)
}

func (h *windowHandler) LeaveRoom(context.Context, *msg.CSLeaveRoom) (*msg.SCLeaveRoom, error) {
	h.calls++
	return &msg.SCLeaveRoom{}, nil
}

func windowCommands(t *testing.T, n int) []*intra.TunnelRequest {
	t.Helper()
	data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	parts := make([]*intra.TunnelRequest, n)
	for i := range parts {
		parts[i] = &intra.TunnelRequest{Obj: 72, Index: int32(i + 1), ConnId: 5, Data: data}
	}
	return parts
}

type windowStream struct {
	*fragmentStream
	before  func(*intra.TunnelRequest)
	sendErr error
	replies []*intra.TunnelResponse
}

func (s *windowStream) Recv() (*intra.TunnelRequest, error) {
	p, err := s.fragmentStream.Recv()
	if err == nil && s.before != nil && !p.Envelope.Bind {
		s.before(p)
	}
	return p, err
}

func (s *windowStream) Send(out *intra.TunnelResponse) error {
	if !out.GetEnvelope().GetBind() && out.Index >= windowSize-1 {
		s.replies = append(s.replies, proto.CloneOf(out))
		if s.sendErr != nil {
			return s.sendErr
		}
	}
	return s.fragmentStream.Send(out)
}

func checkWindowReply(t *testing.T, in *intra.TunnelRequest, out *intra.TunnelResponse, full bool) {
	t.Helper()
	want := &intra.TunnelResponse{Index: in.Index, ConnId: in.ConnId, Obj: in.Obj, Mod: in.Mod, Seq: in.Seq, Envelope: ownership.Reply(in.Envelope)}
	var body proto.Message = &msg.SCRoomDetail{Room: &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: in.Obj}}}
	if full {
		want.Mod = int32(mod.ModuleID_System)
		want.Seq = int32(seq.SystemSeq_ServerUnexpectedErr)
		body = &msg.SCServerUnexpectedErr{Mod: in.Mod, Seq: in.Seq, Msg: "room_command_window_full"}
	}
	data, err := proto.Marshal(body)
	require.NoError(t, err)
	want.Data = data
	require.True(t, proto.Equal(want, out), "unexpected reply at index %d", in.Index)
}

func TestRoomWindowFull(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		h := new(windowHandler)
		svc.svc.Room = h
		parts := windowCommands(t, windowSize+1)
		s := &windowStream{fragmentStream: signedStream(t, parts)}
		err := svc.Tunnel(s)
		t.Logf("requests=%d replies=%d executions=%d remaining=%d error=%v", len(parts), s.sent, h.calls, len(s.parts), err)
		require.NoError(t, err)
		require.Empty(t, s.parts)
		require.Equal(t, windowSize, h.calls)
		require.Equal(t, len(parts), s.sent)
		require.Len(t, s.replies, 3)
		for i, out := range s.replies {
			checkWindowReply(t, parts[windowSize-2+i], out, i == 2)
		}
	})
}

func TestRoomWindowFirstAndRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		h := new(windowHandler)
		svc.svc.Room = h
		require.NoError(t, svc.Tunnel(signedStream(t, windowCommands(t, windowSize))))
		parts := windowCommands(t, 3)
		for i, p := range parts {
			p.Index = windowSize + 1 + int32(i)
		}
		s := &windowStream{fragmentStream: signedStream(t, parts)}
		// Start a fresh stream on the same activation. The first rejection must
		// consume the hello sequence and must not constrain later deadlines.
		s.parts[0].Seq = int32(seq.RoomSeq_LeaveRoom)
		parts[0].Seq = s.parts[0].Seq
		parts[0].Data = nil
		s.before = func(p *intra.TunnelRequest) {
			switch p {
			case parts[1]:
				time.Sleep(30*time.Second - time.Millisecond)
			case parts[2]:
				time.Sleep(time.Millisecond)
			}
			signFrame(t, p, s.ack)
		}
		require.NoError(t, svc.Tunnel(s))
		require.Len(t, s.replies, 3)
		for i, out := range s.replies {
			checkWindowReply(t, parts[i], out, i < 2)
		}
		require.Equal(t, windowSize+1, h.calls)
	})
}

func TestRoomWindowGuards(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil)
		parts := windowCommands(t, windowSize-1)
		initial := signedStream(t, parts)
		bind := proto.CloneOf(initial.parts[0])
		replay := proto.CloneOf(parts[0])
		require.NoError(t, svc.Tunnel(initial))
		check := func(s *fragmentStream, code codes.Code) {
			t.Helper()
			require.Equal(t, code, status.Code(svc.Tunnel(s)))
			require.Zero(t, s.sent)
		}
		// A first fragment consumes the last slot. A plain continuation is
		// never eligible for an in-band rejection.
		check(signedStream(t, []*intra.TunnelRequest{detailFragments(t, 72)[0], windowCommands(t, 1)[0]}), codes.ResourceExhausted)
		// Failure to deliver a refusal must stop the stream without retrying
		// or reading the next command. The oldest accepted key remains live.
		pending := windowCommands(t, 2)
		pending[0].Index = windowSize + 1
		failed := &windowStream{fragmentStream: signedStream(t, pending), sendErr: status.Error(codes.Unavailable, "send failed")}
		require.ErrorIs(t, svc.Tunnel(failed), failed.sendErr)
		require.Len(t, failed.replies, 1)
		require.Len(t, failed.parts, 1)
		check(&fragmentStream{parts: []*intra.TunnelRequest{bind, replay}}, codes.AlreadyExists)
		for _, bad := range []*intra.TunnelRequest{
			detailFragments(t, 72)[0],
			{Obj: 72, FragId: 1},
			{Obj: 72, FragIndex: 1},
			{Obj: 72, FragCount: 1},
			{Obj: 72, Data: make([]byte, maxRoomRequestBytes+1)},
		} {
			check(signedStream(t, []*intra.TunnelRequest{bad}), codes.ResourceExhausted)
		}
		for _, change := range []func(*intra.TunnelRequest){
			func(p *intra.TunnelRequest) { p.Envelope.Epoch++ },
			func(p *intra.TunnelRequest) { p.Envelope.Session += "x" },
			func(p *intra.TunnelRequest) { p.Envelope.Uid++ },
			func(p *intra.TunnelRequest) { p.Envelope.Digest[0]++ },
			func(p *intra.TunnelRequest) { p.Obj++ },
			func(*intra.TunnelRequest) { time.Sleep(15 * time.Second) },
		} {
			s := signedStream(t, windowCommands(t, 1))
			change(s.parts[1])
			check(s, codes.InvalidArgument)
		}
	})
}

func (h *windowHandler) RoomList(context.Context, *msg.CSRoomList) (*msg.SCRoomList, error) {
	h.calls++
	return &msg.SCRoomList{}, nil
}

func TestRoomWindowRoomOneAndList(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		for _, list := range []bool{true, false} {
			h := new(windowHandler)
			svc.svc.Room = h
			bind := hello(1)
			token := frameToken(1)
			data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 1})
			require.NoError(t, err)
			if list {
				bind.Seq = int32(seq.RoomSeq_RoomList)
				token = ownership.Token{}
				data = nil
			}
			identity := ownership.Binding(2, bind.Envelope.Session, token)
			parts := []*intra.TunnelRequest{bind}
			for i := 1; i <= windowSize+1; i++ {
				p := &intra.TunnelRequest{Mod: bind.Mod, Seq: bind.Seq, Obj: 1, Index: int32(i), ConnId: 5, Data: data}
				signFrame(t, p, identity)
				parts = append(parts, p)
			}
			s := &windowStream{fragmentStream: &fragmentStream{parts: parts, md: gateMetadata("1")}}
			err = svc.Tunnel(s)
			require.Equal(t, windowSize, h.calls)
			if list {
				require.Equal(t, codes.ResourceExhausted, status.Code(err))
				require.Equal(t, windowSize, s.sent)
			} else {
				require.NoError(t, err)
				require.Equal(t, windowSize+1, s.sent)
				require.Len(t, s.replies, 3)
				checkWindowReply(t, parts[windowSize+1], s.replies[2], true)
			}
		}
	})
}

func TestRoomWindowRecheckBeforeSend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		s := signedStream(t, windowCommands(t, 1))
		b, err := svc.uc.Bind(xcontext.TransferToServerContext(s.Context()), false, false)
		require.NoError(t, err)
		defer b.Close()
		stream := roomStream{TunnelService_TunnelServer: s, binding: b}
		p := s.parts[1]
		time.Sleep(15 * time.Second)
		require.Equal(t, codes.DeadlineExceeded, status.Code(stream.rejectFull(p)))
		signFrame(t, p, ownership.Binding(2, s.parts[0].Envelope.Session, b.Token()))
		svc.uc.Drain()
		require.False(t, b.Valid())
		require.Equal(t, codes.Unavailable, status.Code(stream.rejectFull(p)))
		require.Zero(t, s.sent)
	})
}
