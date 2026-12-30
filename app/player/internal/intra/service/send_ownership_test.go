package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const playerOwnershipWait = 5 * time.Second

type ownershipUserServer struct {
	msg.UnimplementedUserServiceServer
}

func (ownershipUserServer) Login(ctx context.Context, _ *msg.CSLogin) (*msg.SCLogin, error) {
	c := ctx.(core.Context)
	if err := c.Push(int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerLogout), c.UID(), &msg.SCServerLogout{}); err != nil {
		return nil, err
	}
	return &msg.SCLogin{Code: msg.SCLogin_Succeeded, Newborn: true}, nil
}

type playerRecvItem struct {
	req *intra.TunnelRequest
	err error
}

type capturePlayerStream struct {
	intra.TunnelService_TunnelServer
	ctx             context.Context
	recvCh          chan playerRecvItem
	stopRecv        chan struct{}
	stopOnce        sync.Once
	recvEntered     chan struct{}
	recvEnteredOnce sync.Once
	recvExited      chan struct{}
	recvExitedOnce  sync.Once
	ackCh           chan *binding.Envelope
	sentCh          chan struct{}
	mu              sync.Mutex
	captured        []*intra.TunnelResponse
	failAt          int
	sendErr         error
}

func newCapturePlayerStream(ctx context.Context, failAt int, sendErr error) *capturePlayerStream {
	return &capturePlayerStream{
		ctx:         ctx,
		recvCh:      make(chan playerRecvItem, 4),
		stopRecv:    make(chan struct{}),
		recvEntered: make(chan struct{}),
		recvExited:  make(chan struct{}),
		ackCh:       make(chan *binding.Envelope, 1),
		sentCh:      make(chan struct{}, 4),
		failAt:      failAt,
		sendErr:     sendErr,
	}
}

func (s *capturePlayerStream) Context() context.Context { return s.ctx }

func (s *capturePlayerStream) stop() {
	s.stopOnce.Do(func() { close(s.stopRecv) })
}

func (s *capturePlayerStream) Recv() (*intra.TunnelRequest, error) {
	s.recvEnteredOnce.Do(func() { close(s.recvEntered) })
	select {
	case item := <-s.recvCh:
		if item.err != nil {
			s.recvExitedOnce.Do(func() { close(s.recvExited) })
		}
		return item.req, item.err
	case <-s.stopRecv:
		s.recvExitedOnce.Do(func() { close(s.recvExited) })
		return nil, io.EOF
	case <-s.ctx.Done():
		s.recvExitedOnce.Do(func() { close(s.recvExited) })
		return nil, s.ctx.Err()
	}
}

func (s *capturePlayerStream) Send(p *intra.TunnelResponse) error {
	if p.GetEnvelope().GetBind() {
		s.ackCh <- p.Envelope
		return nil
	}
	s.mu.Lock()
	// Retain the raw pointer without cloning to assert post-Send ownership.
	s.captured = append(s.captured, p)
	idx := len(s.captured)
	s.mu.Unlock()
	s.sentCh <- struct{}{}
	if s.failAt > 0 && idx == s.failAt {
		return s.sendErr
	}
	return nil
}

func (s *capturePlayerStream) snapshot() []*intra.TunnelResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*intra.TunnelResponse, len(s.captured))
	copy(out, s.captured)
	return out
}

func playerGateContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), playerOwnershipWait)
	t.Cleanup(cancel)
	return metadata.NewIncomingContext(ctx, metadata.Pairs(
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxStatus, "1",
		xcontext.CtxSID, "5",
		xcontext.CtxColor, profile.Color(),
	))
}

func newPlayerOwnershipTunnel(t *testing.T) (*TunnelService, *core.Manager) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := new(gateStore)
	do := domain.NewUserDomain(userStore{g})
	m, stop := core.NewManagerWithSID(log, g, do, startup.ServerID(5))
	t.Cleanup(stop)
	m.RegisterOnCreatedEvent(func(ctx core.Context) error {
		ctx.User().SID = ctx.SID()
		return nil
	})
	svc := NewTunnelService(log, m, services.NewPlayerServices(nil, nil, nil, nil, ownershipUserServer{})).(*TunnelService)
	return svc, m
}

func waitAck(t *testing.T, ackCh <-chan *binding.Envelope, errCh <-chan error) *binding.Envelope {
	t.Helper()
	timer := time.NewTimer(playerOwnershipWait)
	defer timer.Stop()
	select {
	case b := <-ackCh:
		return b
	case err := <-errCh:
		t.Fatalf("tunnel exited before bind ack: %v", err)
	case <-timer.C:
		t.Fatal("timed out waiting for bind ack")
	}
	return nil
}

func waitSignal(t *testing.T, ch <-chan struct{}, errCh <-chan error, label string) {
	t.Helper()
	timer := time.NewTimer(playerOwnershipWait)
	defer timer.Stop()
	select {
	case <-ch:
		return
	case err := <-errCh:
		t.Fatalf("stream exited before %s: %v", label, err)
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitDone(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	timer := time.NewTimer(playerOwnershipWait)
	defer timer.Stop()
	select {
	case <-ch:
		return
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitErr(t *testing.T, errCh <-chan error, label string) error {
	t.Helper()
	timer := time.NewTimer(playerOwnershipWait)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", label)
	}
	return nil
}

func expectedPlayerPush(t *testing.T, b *binding.Envelope, index int32) *intra.TunnelResponse {
	t.Helper()
	data, err := proto.Marshal(&msg.SCServerLogout{})
	require.NoError(t, err)
	return &intra.TunnelResponse{
		Index:    index,
		Mod:      int32(mod.ModuleID_System),
		Seq:      int32(seq.SystemSeq_ServerLogout),
		Obj:      17,
		Data:     data,
		Envelope: ownership.Reply(b),
	}
}

func expectedPlayerLoginReply(t *testing.T, req *intra.TunnelRequest) *intra.TunnelResponse {
	t.Helper()
	data, err := proto.Marshal(&msg.SCLogin{Code: msg.SCLogin_Succeeded, Newborn: true})
	require.NoError(t, err)
	return &intra.TunnelResponse{
		Index:    req.Index,
		Mod:      req.Mod,
		Seq:      req.Seq,
		Obj:      req.Obj,
		Data:     data,
		Envelope: ownership.Reply(req.Envelope),
	}
}

func TestPlayerSendOwnershipReplyAndPush(t *testing.T) {
	t.Parallel()
	sendErr := errors.New("player stream send failed")
	for _, tc := range []struct {
		name      string
		failAt    int
		sendErr   error
		wantCount int
		expectEOF bool
	}{
		{name: "ok", wantCount: 2, expectEOF: true},
		{name: "push_send_error", failAt: 1, sendErr: sendErr, wantCount: 1},
		{name: "reply_send_error", failAt: 2, sendErr: sendErr, wantCount: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _ := newPlayerOwnershipTunnel(t)
			stream := newCapturePlayerStream(playerGateContext(t), tc.failAt, tc.sendErr)
			defer stream.stop()

			errCh := make(chan error, 1)
			go func() { errCh <- svc.Tunnel(stream) }()

			stream.recvCh <- playerRecvItem{
				req: &intra.TunnelRequest{Obj: 17, Envelope: ownership.Binding(17, tc.name, ownership.Token{})},
			}
			b := waitAck(t, stream.ackCh, errCh)
			req := command(t, b, "login")
			stream.recvCh <- playerRecvItem{req: req}
			if tc.expectEOF {
				stream.recvCh <- playerRecvItem{err: io.EOF}
			}

			err := waitErr(t, errCh, "tunnel exit")
			if tc.sendErr != nil {
				require.ErrorIs(t, err, tc.sendErr)
			} else {
				require.NoError(t, err)
				waitDone(t, stream.recvExited, "recv exit")
			}

			got := stream.snapshot()
			require.Len(t, got, tc.wantCount)
			require.True(t, proto.Equal(expectedPlayerPush(t, b, 1), got[0]))
			if tc.wantCount == 2 {
				require.True(t, proto.Equal(expectedPlayerLoginReply(t, req), got[1]))
			}
		})
	}
}

func TestPlayerSendOwnershipAsyncPush(t *testing.T) {
	t.Parallel()
	sendErr := errors.New("player async push send failed")
	for _, tc := range []struct {
		name    string
		failAt  int
		sendErr error
	}{
		{name: "ok"},
		{name: "send_error", failAt: 1, sendErr: sendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, m := newPlayerOwnershipTunnel(t)
			ctx := xcontext.TransferToServerContext(playerGateContext(t))
			out := make(chan xnet.TunnelMessage, 4)
			reply := core.NewResponser(func(msg xnet.TunnelMessage) error {
				out <- msg
				return nil
			})
			session, err := m.Connect(ctx, 17, reply)
			require.NoError(t, err)
			defer session.Close()

			b := ownership.Binding(17, tc.name, session.Token())
			stream := newCapturePlayerStream(playerGateContext(t), tc.failAt, tc.sendErr)
			defer stream.stop()

			errCh := make(chan error, 1)
			go func() { errCh <- svc.run(stream, session, b, out) }()

			waitSignal(t, stream.recvEntered, errCh, "recv enter")
			require.NoError(t, reply.Push(int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerLogout), 17, &msg.SCServerLogout{}))

			if tc.sendErr == nil {
				waitSignal(t, stream.sentCh, errCh, "async push send")
				stream.recvCh <- playerRecvItem{err: io.EOF}
				require.NoError(t, waitErr(t, errCh, "run exit"))
			} else {
				require.ErrorIs(t, waitErr(t, errCh, "run error exit"), tc.sendErr)
				session.Close()
				stream.stop()
			}
			waitDone(t, stream.recvExited, "recv exit")

			got := stream.snapshot()
			require.Len(t, got, 1)
			require.True(t, proto.Equal(expectedPlayerPush(t, b, 1), got[0]))
		})
	}
}

func TestPlayerSendOwnershipPreSendReject(t *testing.T) {
	t.Parallel()
	_, m := newPlayerOwnershipTunnel(t)
	ctx := xcontext.TransferToServerContext(playerGateContext(t))
	reply := core.NewResponser(func(xnet.TunnelMessage) error { return nil })
	session, err := m.Connect(ctx, 17, reply)
	require.NoError(t, err)
	defer session.Close()

	b := ownership.Binding(17, "pre", session.Token())
	stream := newCapturePlayerStream(playerGateContext(t), 0, nil)
	var pushes pushSequence

	require.ErrorIs(t, pushes.send(stream, session, b, &intra.TunnelResponse{Obj: 18}), ownership.ErrEnvelope)
	require.ErrorIs(t, pushes.send(stream, session, b, &intra.TunnelResponse{
		Obj:      17,
		Envelope: ownership.Binding(17, "other", session.Token()),
	}), ownership.ErrEnvelope)

	session.Close()
	require.ErrorIs(t, pushes.send(stream, session, b, &intra.TunnelResponse{Obj: 17}), ownership.ErrFenced)
	require.Error(t, core.SendFunc(stream, nil))
	require.Empty(t, stream.snapshot())
}
