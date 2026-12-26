package service

import (
	"context"
	"crypto/sha256"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func markRead(t *testing.T, p *intra.TunnelRequest, n int) {
	t.Helper()
	e := p.Envelope
	e.CommandId = "rd1:" + e.Session + ":" + strconv.Itoa(n)
	e.Digest = nil
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	e.Digest = sum[:]
}

func TestOrderedReadScope(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil).(*TunnelService)
	h := new(windowHandler)
	svc.svc.Room = h
	check := func(s *fragmentStream) {
		t.Helper()
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
	}
	one := func() *fragmentStream { return signedStream(t, windowCommands(t, 1)) }
	write := one()
	write.parts[0].Seq = int32(seq.RoomSeq_LeaveRoom)
	write.parts[1].Seq = write.parts[0].Seq
	write.parts[1].Data = nil
	markRead(t, write.parts[1], 1)
	check(write)
	for _, i := range []int{0, 1} {
		parts := detailFragments(t, 72)
		s := signedStream(t, parts)
		if i == 1 {
			parts[i].FragId, parts[i].FragCount, parts[i].FragIndex = 0, 0, 0
		}
		markRead(t, parts[i], 1)
		check(s)
	}
	for _, list := range []bool{true, false} {
		s := one()
		s.md = gateMetadata("1")
		s.parts[0].Obj = 1
		p := s.parts[1]
		p.Obj = 1
		p.Data = nil
		if list {
			s.parts[0].Seq = int32(seq.RoomSeq_RoomList)
			p.Seq = s.parts[0].Seq
			p.Envelope = ownership.Reply(s.parts[0].Envelope)
			p.Envelope.DeadlineMs = time.Now().Add(time.Second).UnixMilli()
		} else {
			p.Envelope.ActivationId = frameToken(1).ActivationID
		}
		markRead(t, p, 1)
		if list {
			check(s)
		} else {
			require.NoError(t, svc.Tunnel(s))
			require.Equal(t, 1, s.sent)
		}
	}
	require.Equal(t, 1, h.calls)
}

func checkRejection(t *testing.T, p *intra.TunnelRequest, r *intra.TunnelResponse, reason string) {
	t.Helper()
	body, err := proto.Marshal(&msg.SCServerUnexpectedErr{Mod: p.Mod, Seq: p.Seq, Msg: reason})
	require.NoError(t, err)
	require.True(t, proto.Equal(&intra.TunnelResponse{ConnId: p.ConnId, Obj: p.Obj, Index: p.Index,
		Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr),
		Data: body, Envelope: ownership.Reply(p.Envelope)}, r))
}

func TestOrderedWindowRejectAndRecover(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		h := new(windowHandler)
		svc.svc.Room = h
		for range 1024 {
			s := signedStream(t, windowCommands(t, 1))
			markRead(t, s.parts[1], 1)
			require.NoError(t, svc.Tunnel(s))
		}
		require.Equal(t, 1024, h.calls)
		time.Sleep(29 * time.Second)
		parts := windowCommands(t, 2)
		parts[0].Index = windowSize
		parts[1].Index = windowSize + 1
		s := &windowStream{fragmentStream: signedStream(t, parts)}
		bind := s.parts[0]
		markRead(t, parts[0], 3)
		parts[1].Seq = int32(seq.RoomSeq_LeaveRoom)
		parts[1].Data = nil
		signFrame(t, parts[1], parts[1].Envelope)
		require.NoError(t, svc.Tunnel(s))
		require.Len(t, s.replies, 2)
		checkRejection(t, parts[0], s.replies[0], "room_read_window_full")
		require.Equal(t, parts[1].Seq, s.replies[1].Seq)
		require.Equal(t, 1025, h.calls)
		time.Sleep(time.Second)
		fresh := proto.CloneOf(parts[0])
		fresh.Envelope.DeadlineMs++
		markRead(t, fresh, 1)
		after := &windowStream{fragmentStream: &fragmentStream{parts: []*intra.TunnelRequest{bind, fresh, parts[0]}}}
		require.NoError(t, svc.Tunnel(after))
		require.Len(t, after.replies, 2)
		checkWindowReply(t, fresh, after.replies[0], false)
		checkRejection(t, parts[0], after.replies[1], "room_read_window_full")
		require.Equal(t, 1026, h.calls)
	})
}

type busyDetail struct {
	detailServer
	errors []error
}

func (h *busyDetail) RoomDetail(ctx context.Context, req *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	err := h.errors[0]
	h.errors = h.errors[1:]
	if err != nil {
		return nil, err
	}
	return h.detailServer.RoomDetail(ctx, req)
}

func TestOrderedBusyIsCorrelatedAndConsumesID(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil).(*TunnelService)
	h := &busyDetail{errors: []error{space.ErrReadBusy, ownership.ErrUnknown, nil}}
	svc.svc.Room = h
	parts := windowCommands(t, 3)
	s := &windowStream{fragmentStream: signedStream(t, parts)}
	bind := s.parts[0]
	for i, p := range parts {
		p.Index += windowSize
		markRead(t, p, i+1)
	}
	require.NoError(t, svc.Tunnel(s))
	require.Len(t, s.replies, 3)
	checkRejection(t, parts[0], s.replies[0], "room_read_busy")
	checkRejection(t, parts[1], s.replies[1], "")
	checkWindowReply(t, parts[2], s.replies[2], false)
	replay := &fragmentStream{parts: []*intra.TunnelRequest{bind, parts[0]}}
	require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(replay)))
	require.Zero(t, replay.sent)
}

func TestOrderedReadWithFullOrdinaryWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		svc := testTunnel(t, nil).(*TunnelService)
		h := new(windowHandler)
		svc.svc.Room = h
		parts := windowCommands(t, windowSize+2)
		s := &windowStream{fragmentStream: signedStream(t, parts)}
		markRead(t, parts[windowSize+1], 1)
		require.NoError(t, svc.Tunnel(s))
		require.Len(t, s.replies, 4)
		checkWindowReply(t, parts[windowSize], s.replies[2], true)
		checkWindowReply(t, parts[windowSize+1], s.replies[3], false)
		require.Equal(t, windowSize+1, h.calls)
	})
}
