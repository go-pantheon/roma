package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-net/client"
	tcp "github.com/go-pantheon/fabrica-net/tcp/client"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	mercuryclient "github.com/go-pantheon/roma/mercury/client"
	"github.com/go-pantheon/roma/pkg/ownership"
	"google.golang.org/protobuf/proto"
)

const mercuryTCPExchangeTimeout = 5 * time.Second

var errMercuryTCPHandshakeRejected = errors.New("mercury tcp handshake rejected")

func marshalTCPHandshakePacket(uid, sid int64) (xnet.Pack, error) {
	return proto.Marshal(&clipkt.Packet{
		Mod:     int32(climod.ModuleID_System),
		Seq:     int32(cliseq.SystemSeq_Handshake),
		RouteId: uid,
		Obj:     sid,
	})
}

func decodeFrameCopy(codec xnet.Codec) (xnet.Pack, error) {
	pack, free, err := codec.Decode()
	if err != nil {
		return nil, err
	}
	if free != nil {
		defer free()
	}
	return bytes.Clone(pack), nil
}

// loopbackGuildTCPServer is a minimal loopback TCP transport adapter that
// terminates fabrica-net length-prefixed frames and forwards authenticated
// client packets directly onto a real guild.Runtime without duplicating guild
// business logic.
type loopbackGuildTCPServer struct {
	ctx              context.Context
	cancel           context.CancelFunc
	stopWatch        func() bool
	rt               *guild.Runtime
	ln               net.Listener
	releaseHandshake <-chan struct{}

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	before map[int64]map[int][]xnet.Pack
	after  map[int64]map[int][]xnet.Pack
	wg     sync.WaitGroup
}

func newLoopbackGuildTCPServer(ctx context.Context, rt *guild.Runtime) (*loopbackGuildTCPServer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback tcp: %w", err)
	}
	ap, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 {
		_ = ln.Close()
		return nil, fmt.Errorf("invalid loopback tcp address %q", ln.Addr().String())
	}

	srvCtx, cancel := context.WithCancel(ctx)
	s := &loopbackGuildTCPServer{
		ctx:    srvCtx,
		cancel: cancel,
		rt:     rt,
		ln:     ln,
		conns:  make(map[net.Conn]struct{}),
		before: make(map[int64]map[int][]xnet.Pack),
		after:  make(map[int64]map[int][]xnet.Pack),
	}
	s.stopWatch = context.AfterFunc(ctx, func() {
		_ = s.closeTransport()
	})
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *loopbackGuildTCPServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *loopbackGuildTCPServer) QueueBeforeReply(uid int64, callNum int, frames ...xnet.Pack) {
	s.queueFrames(s.before, uid, callNum, frames)
}

func (s *loopbackGuildTCPServer) QueueAfterReply(uid int64, callNum int, frames ...xnet.Pack) {
	s.queueFrames(s.after, uid, callNum, frames)
}

func (s *loopbackGuildTCPServer) queueFrames(dst map[int64]map[int][]xnet.Pack, uid int64, callNum int, frames []xnet.Pack) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dst[uid] == nil {
		dst[uid] = make(map[int][]xnet.Pack)
	}
	for _, f := range frames {
		dst[uid][callNum] = append(dst[uid][callNum], bytes.Clone(f))
	}
}

func (s *loopbackGuildTCPServer) popFrames(src map[int64]map[int][]xnet.Pack, uid int64, callNum int) []xnet.Pack {
	s.mu.Lock()
	defer s.mu.Unlock()
	byCall := src[uid]
	if byCall == nil {
		return nil
	}
	frames := byCall[callNum]
	delete(byCall, callNum)
	return frames
}

func (s *loopbackGuildTCPServer) closeTransport() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancel()
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()

	err := s.ln.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *loopbackGuildTCPServer) Close() error {
	if s.stopWatch != nil {
		s.stopWatch()
	}
	err := s.closeTransport()
	s.wg.Wait()
	return err
}

func (s *loopbackGuildTCPServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()

		go s.handleConn(conn)
	}
}

func (s *loopbackGuildTCPServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	codec := frame.New(conn)
	helloRaw, err := decodeFrameCopy(codec)
	if err != nil {
		return
	}
	hello := new(clipkt.Packet)
	if err := proto.Unmarshal(helloRaw, hello); err != nil ||
		hello.Mod != int32(climod.ModuleID_System) ||
		hello.Seq != int32(cliseq.SystemSeq_Handshake) ||
		hello.RouteId <= 0 || hello.Obj <= 0 {
		return
	}
	if s.releaseHandshake != nil {
		select {
		case <-s.releaseHandshake:
		case <-s.ctx.Done():
			return
		}
	}
	if err := codec.Encode(helloRaw); err != nil {
		return
	}

	gs := &guildPacketSession{
		rt:  s.rt,
		uid: hello.RouteId,
		sid: hello.Obj,
	}
	defer gs.close()

	callNum := 0
	for {
		raw, err := decodeFrameCopy(codec)
		if err != nil {
			return
		}
		req := new(clipkt.Packet)
		if err := proto.Unmarshal(raw, req); err != nil {
			return
		}

		callNum++
		for _, framePack := range s.popFrames(s.before, hello.RouteId, callNum) {
			if err := codec.Encode(framePack); err != nil {
				return
			}
		}

		replyData, err := gs.execute(s.ctx, req)
		if err != nil {
			return
		}
		wire, err := marshalGuildReplyPacket(req, replyData)
		if err != nil {
			return
		}
		if err := codec.Encode(wire); err != nil {
			return
		}

		for _, framePack := range s.popFrames(s.after, hello.RouteId, callNum) {
			if err := codec.Encode(framePack); err != nil {
				return
			}
		}
	}
}

type mercuryTCPClient struct {
	tcpCli  *tcp.Client
	dialog  xnet.ClientDialog
	client  *mercuryclient.Client
	stopMu  sync.Mutex
	stopped bool
}

// dialMercuryTCPClient wires a real fabrica-net tcp.Client Dialog directly into
// a formal mercury/client.Client without host-side auth polling or extra auth
// timeouts; authentication synchronization is owned by formal Worker.Exchange
// via Dialog.WaitAuthedContext.
func dialMercuryTCPClient(
	ctx context.Context,
	addr string,
	uid, sid int64,
	logger *slog.Logger,
	onNotice func(mercuryclient.Notice),
	onPush func(*clipkt.Packet),
) (*mercuryTCPClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wantHello, err := marshalTCPHandshakePacket(uid, sid)
	if err != nil {
		return nil, fmt.Errorf("marshal tcp handshake uid=%d: %w", uid, err)
	}

	var authErr atomic.Pointer[error]
	handshakePack := func(_ uint64) (xnet.Pack, error) {
		return bytes.Clone(wantHello), nil
	}
	authFunc := func(_ context.Context, pack xnet.Pack) (xnet.Session, error) {
		if !bytes.Equal(pack, wantHello) {
			err := errMercuryTCPHandshakeRejected
			authErr.CompareAndSwap(nil, &err)
			return nil, err
		}
		return xnet.NewSession(uid, demoColor, 1, xnet.WithSID(sid)), nil
	}

	tcpCli := tcp.NewClient(uid, addr, handshakePack, client.WithAuthFunc(authFunc))
	if err := tcpCli.Start(ctx); err != nil {
		return nil, fmt.Errorf("start tcp client uid=%d: %w", uid, err)
	}

	stopTCP := func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mercuryTCPExchangeTimeout)
		defer cancel()
		_ = tcpCli.Stop(stopCtx)
	}

	dialog, ok := tcpCli.DefaultDialog()
	if !ok {
		stopTCP()
		if recorded := authErr.Load(); recorded != nil {
			return nil, fmt.Errorf("auth tcp client uid=%d: %w", uid, *recorded)
		}
		return nil, fmt.Errorf("tcp dialog unavailable uid=%d", uid)
	}

	cli, err := mercuryclient.New(mercuryclient.Config{
		UID:             uid,
		Logger:          logger,
		Session:         xnet.DefaultSession(),
		Dialog:          dialog,
		ExchangeTimeout: mercuryTCPExchangeTimeout,
		OnNotice:        onNotice,
		OnPush:          onPush,
	})
	if err != nil {
		stopTCP()
		return nil, fmt.Errorf("new mercury client uid=%d: %w", uid, err)
	}

	return &mercuryTCPClient{
		tcpCli: tcpCli,
		dialog: dialog,
		client: cli,
	}, nil
}

func waitDialogReceiveClosed(ctx context.Context, dialog xnet.ClientDialog) error {
	for {
		select {
		case _, ok := <-dialog.Receive():
			if !ok {
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("tcp dialog receive channel not closed on stop: %w", ctx.Err())
		}
	}
}

func (c *mercuryTCPClient) Close(ctx context.Context) error {
	c.stopMu.Lock()
	if c.stopped {
		c.stopMu.Unlock()
		return nil
	}
	c.stopped = true
	c.stopMu.Unlock()

	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mercuryTCPExchangeTimeout)
	defer cancel()

	var errs []error
	if c.client != nil {
		if err := c.client.Stop(stopCtx); err != nil {
			errs = append(errs, fmt.Errorf("mercury client stop: %w", err))
		}
	}
	if c.tcpCli != nil {
		if err := c.tcpCli.Stop(stopCtx); err != nil {
			errs = append(errs, fmt.Errorf("tcp client stop: %w", err))
		}
	}
	if c.dialog != nil {
		if err := waitDialogReceiveClosed(stopCtx, c.dialog); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// verifyMercuryTCPDialogLoop exercises the real loopback TCP transport path:
// tcp.NewClient -> fabrica-net Dialog -> formal mercury/client.Client ->
// real guild.Runtime, including multi-frame send/receive, idle notice delivery,
// clean Stop + DrainResult, and rejected-handshake verification.
func verifyMercuryTCPDialogLoop(
	ctx context.Context,
	logger *slog.Logger,
	node ownership.Node,
	noticeFrames [2][]byte,
	legacyPushWire []byte,
) error {
	store := newMemoryGuildStore(guildDemoID, node)
	gr := guild.New(store, node)
	var drainOnce sync.Once
	var drainErr error
	drainRuntime := func() error {
		drainOnce.Do(func() {
			drainErr = gr.DrainResult()
		})
		return drainErr
	}
	defer func() { _ = drainRuntime() }()

	srv, err := newLoopbackGuildTCPServer(ctx, gr)
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()

	srv.QueueBeforeReply(mercuryLeaderUID, 1, noticeFrames[0], legacyPushWire, noticeFrames[1])
	// Leader makes 3 requests in runMercuryGuildScenario (Create, Approve, Detail);
	// send one trailing notice after the 3rd reply to exercise idle ReceiveNotice
	// over the real TCP Dialog without extra server-side push plumbing.
	srv.QueueAfterReply(mercuryLeaderUID, 3, noticeFrames[0])
	srv.QueueBeforeReply(mercuryApplicantUID, 2, noticeFrames[0], noticeFrames[1])

	var leaderNotices []string
	var leaderLegacyPushes int
	leaderConn, err := dialMercuryTCPClient(
		ctx,
		srv.Addr(),
		mercuryLeaderUID,
		mercuryLeaderSID,
		logger,
		func(n mercuryclient.Notice) {
			leaderNotices = append(leaderNotices, n.Text)
		},
		func(p *clipkt.Packet) {
			if p.Mod == int32(climod.ModuleID_User) && p.Seq == int32(cliseq.UserSeq_PushSyncUser) {
				leaderLegacyPushes++
			}
		},
	)
	if err != nil {
		return err
	}
	defer func() { _ = leaderConn.Close(ctx) }()

	var applicantNotices []string
	applicantConn, err := dialMercuryTCPClient(
		ctx,
		srv.Addr(),
		mercuryApplicantUID,
		mercuryApplicantSID,
		logger,
		func(n mercuryclient.Notice) {
			applicantNotices = append(applicantNotices, n.Text)
		},
		nil,
	)
	if err != nil {
		return err
	}
	defer func() { _ = applicantConn.Close(ctx) }()

	if err := runMercuryGuildScenario(ctx, leaderConn.client, applicantConn.client, &leaderNotices, &applicantNotices, &leaderLegacyPushes); err != nil {
		return fmt.Errorf("tcp dialog guild scenario: %w", err)
	}

	idleNotice, err := leaderConn.client.ReceiveNotice(ctx)
	if err != nil {
		return fmt.Errorf("tcp dialog idle receive notice: %w", err)
	}
	if idleNotice.Text != leaderNotices[0] {
		return fmt.Errorf("tcp dialog idle notice mismatch: got %q want %q", idleNotice.Text, leaderNotices[0])
	}

	if err := leaderConn.Close(ctx); err != nil {
		return fmt.Errorf("tcp dialog leader stop: %w", err)
	}
	if err := applicantConn.Close(ctx); err != nil {
		return fmt.Errorf("tcp dialog applicant stop: %w", err)
	}
	if err := srv.Close(); err != nil {
		return fmt.Errorf("tcp dialog server close: %w", err)
	}
	if err := drainRuntime(); err != nil {
		return fmt.Errorf("tcp dialog guild drain: %w", err)
	}
	snap, err := store.Load(guildDemoID)
	if err != nil {
		return fmt.Errorf("tcp dialog guild snapshot missing: %w", err)
	}
	if snap.Version != 3 || store.Held() {
		return fmt.Errorf("unexpected tcp dialog guild snapshot: version=%d held=%t", snap.Version, store.Held())
	}

	return verifyMercuryTCPHandshakeRejected(ctx, logger)
}

func verifyMercuryTCPHandshakeRejected(ctx context.Context, logger *slog.Logger) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen rejecting tcp peer: %w", err)
	}
	stopWatch := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer func() {
		stopWatch()
		_ = ln.Close()
	}()

	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		codec := frame.New(conn)
		if _, err := decodeFrameCopy(codec); err != nil {
			return
		}
		badAck, err := marshalTCPHandshakePacket(mercuryLeaderUID+1, mercuryLeaderSID)
		if err == nil {
			_ = codec.Encode(badAck)
		}
	}()

	conn, err := dialMercuryTCPClient(ctx, ln.Addr().String(), mercuryLeaderUID, mercuryLeaderSID, logger, nil, nil)
	if err != nil {
		_ = ln.Close()
		<-peerDone
		if !errors.Is(err, errMercuryTCPHandshakeRejected) {
			return fmt.Errorf("rejected tcp handshake unexpected dial err: %w", err)
		}
		return nil
	}
	defer func() { _ = conn.Close(ctx) }()

	_, exchangeErr := conn.client.GuildDetail(ctx, guildDemoID)
	closeErr := conn.Close(ctx)
	_ = ln.Close()
	<-peerDone
	if exchangeErr == nil {
		return errors.New("rejected tcp handshake unexpectedly succeeded")
	}
	if !errors.Is(exchangeErr, errMercuryTCPHandshakeRejected) {
		return fmt.Errorf("rejected tcp handshake unexpected err: %w", exchangeErr)
	}
	if conn.client.SentCount() != 0 {
		return fmt.Errorf("rejected tcp handshake sent %d frames, want 0", conn.client.SentCount())
	}
	if closeErr != nil {
		return fmt.Errorf("rejected tcp handshake close: %w", closeErr)
	}
	return nil
}
