package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	tunnels "github.com/go-pantheon/roma/app/player/internal/intra/service"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/gen/app/player/handler"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

const (
	playerServiceName = "roma.player.service"
	demoColor         = "blue"
	demoUID           = int64(17)
	grpcStopTimeout   = 3 * time.Second
	precheckTimeout   = 5 * time.Second
	followerTimeout   = 250 * time.Millisecond
	reconnectWindow   = constants.WorkerReconnectGrace
	managerStopBudget = 10 * time.Second
)

var profileOnce sync.Once

func initProfile() {
	profileOnce.Do(func() {
		profile.Init(playerServiceName, profile.ProfileDev, demoColor, 1, "demo", "roma-player")
	})
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "roma-player:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 1 {
		switch args[0] {
		case "--journey":
			return serveJourney(ctx, stdout)
		case "--sid-journey":
			return serveSIDJourney(ctx, stdin, stdout)
		case "--multi-sid":
			return serveMultiSID(ctx, stdin, stdout)
		case "--admin", "--inventory", "--unlock", "--player-idle", "--check-progression", "--delivery":
			return inventoryDemo(ctx, stdout, args[0])
		case "--routes":
			return listRoutes(stdout)
		}
	}
	if len(args) != 0 {
		return errors.New("用法: roma-player [--admin | --inventory | --unlock | --player-idle | --check-progression | --delivery | --journey | --sid-journey | --multi-sid | --routes]")
	}
	node := newLocalNode(rand.Text())
	repo := newMemoryUserRepo(node, true)
	return serve(ctx, node, repo, stdin, stdout, stderr)
}

func finishPlayer(ctx context.Context, mgr *core.Manager, runErr error) error {
	stopCtx, cancel := context.WithTimeout(context.Background(), managerStopBudget)
	defer cancel()
	return errors.Join(runErr, mgr.Stop(stopCtx), ctx.Err())
}

func serve(ctx context.Context, node *localNode, repo *memoryUserRepo, stdin io.Reader, stdout, stderr io.Writer) error {
	initProfile()
	logger := slog.New(slog.NewTextHandler(stderr, nil))

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := listener.Addr().String()
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 {
		_ = listener.Close()
		return fmt.Errorf("invalid listen address %q", addr)
	}

	mgr, _ := core.NewManager(logger, node, domain.NewUserDomain(repo))
	var stopOnce sync.Once
	var stopErr error
	stopManager := func() error {
		stopOnce.Do(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), managerStopBudget)
			defer cancel()
			stopErr = mgr.Stop(stopCtx)
		})
		return stopErr
	}
	defer func() { _ = stopManager() }()

	pre, err := precheckColdContention(ctx, mgr, repo, node.BootID())
	if err != nil {
		_ = listener.Close()
		return errors.Join(err, stopManager())
	}

	tracker := new(ackTracker)
	grpcServer := grpc.NewServer(grpc.StreamInterceptor(bindOnlyInterceptor(tracker, repo)))
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(playerServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)
	intra.RegisterTunnelServiceServer(grpcServer, tunnels.NewTunnelService(logger, mgr, nil))

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(listener)
	}()

	if _, err := fmt.Fprintf(stdout, "READY %s %s %s\n", addr, pre.token.BootID, pre.token.ActivationID); err != nil {
		hs.Shutdown()
		stopGRPC(grpcServer, grpcStopTimeout)
		return errors.Join(err, <-serveErr, stopManager())
	}

	eof := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stdin)
		eof <- err
	}()

	var waitErr error
	var serveDone bool
	select {
	case err := <-eof:
		waitErr = err
	case err := <-serveErr:
		serveDone = true
		if err != nil {
			waitErr = fmt.Errorf("grpc server failed: %w", err)
		} else {
			waitErr = errors.New("grpc server stopped unexpectedly")
		}
	case <-ctx.Done():
		waitErr = ctx.Err()
	}

	hs.Shutdown()
	if !serveDone {
		stopGRPC(grpcServer, grpcStopTimeout)
		if err := <-serveErr; err != nil && waitErr == nil {
			waitErr = fmt.Errorf("grpc server stop failed: %w", err)
		}
	}

	mgrErr := stopManager()
	if waitErr != nil {
		return errors.Join(waitErr, mgrErr)
	}
	if mgrErr != nil {
		return fmt.Errorf("player manager stop failed: %w", mgrErr)
	}

	snap := repo.Snapshot()
	if err := verifyDemoOutcome(demoUID, pre.token, pre.closedAt, reconnectWindow, node.Valid(), tracker.snapshot(), snap); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "RELEASED %d %d\n", demoUID, snap.version)
	return err
}

type precheckResult struct {
	token    ownership.Token
	closedAt time.Time
}

type connectOutcome struct {
	session *life.Session
	err     error
}

func precheckColdContention(ctx context.Context, mgr *core.Manager, repo *memoryUserRepo, bootID string) (precheckResult, error) {
	preCtx, cancel := context.WithTimeout(ctx, precheckTimeout)
	defer cancel()

	firstDone := make(chan connectOutcome, 1)
	go func() {
		s, err := mgr.Connect(demoGateContext(preCtx, "precheck-1"), demoUID, core.NewResponser(discardSend))
		firstDone <- connectOutcome{session: s, err: err}
	}()

	var firstRes connectOutcome
	firstDoneRead := false
	cleanupFirst := func() {
		repo.ReleaseFirstAcquire()
		if !firstDoneRead {
			firstRes = <-firstDone
			firstDoneRead = true
		}
		if firstRes.session != nil {
			firstRes.session.Close()
		}
	}

	select {
	case <-repo.FirstAcquireEntered():
	case firstRes = <-firstDone:
		firstDoneRead = true
		cleanupFirst()
		if firstRes.err != nil {
			return precheckResult{}, fmt.Errorf("first connect failed before acquire: %w", firstRes.err)
		}
		return precheckResult{}, errors.New("first connect returned without blocking on acquire")
	case <-preCtx.Done():
		cancel()
		cleanupFirst()
		return precheckResult{}, fmt.Errorf("wait first acquire: %w", preCtx.Err())
	}

	secondCtx, secondCancel := context.WithTimeout(preCtx, followerTimeout)
	secondSession, secondErr := mgr.Connect(demoGateContext(secondCtx, "precheck-2"), demoUID, core.NewResponser(discardSend))
	secondCancel()
	if secondSession != nil {
		secondSession.Close()
	}
	if err := checkFollowerTimeout(preCtx, firstDone, secondSession, secondErr, &firstRes, &firstDoneRead); err != nil {
		cancel()
		cleanupFirst()
		return precheckResult{}, err
	}

	repo.ReleaseFirstAcquire()
	select {
	case firstRes = <-firstDone:
		firstDoneRead = true
	case <-preCtx.Done():
		cancel()
		cleanupFirst()
		return precheckResult{}, fmt.Errorf("wait first connect: %w", preCtx.Err())
	}
	if firstRes.err != nil || firstRes.session == nil {
		return precheckResult{}, fmt.Errorf("first connect failed: %w", firstRes.err)
	}
	tok := firstRes.session.Token()
	if tok.Epoch != 1 || tok.BootID != bootID || tok.ActivationID == "" {
		firstRes.session.Close()
		return precheckResult{}, fmt.Errorf("unexpected initial token: %+v", tok)
	}
	firstRes.session.Close()
	closedAt := time.Now()
	snap := repo.Snapshot()
	if snap.acquires != 1 || snap.saves != 1 || snap.releases != 0 || snap.version != 1 || !snap.held || snap.lastToken != tok {
		return precheckResult{}, fmt.Errorf("unexpected post-precheck repo state: %+v", snap)
	}
	return precheckResult{token: tok, closedAt: closedAt}, nil
}

func checkFollowerTimeout(
	preCtx context.Context,
	firstDone <-chan connectOutcome,
	secondSession *life.Session,
	secondErr error,
	firstRes *connectOutcome,
	firstDoneRead *bool,
) error {
	if secondSession != nil || !errors.Is(secondErr, context.DeadlineExceeded) {
		if secondErr != nil {
			return fmt.Errorf("second connect during blocked acquire = (session=%t, err=%w), want (false, DeadlineExceeded)", secondSession != nil, secondErr)
		}
		return fmt.Errorf("second connect during blocked acquire = (session=%t, err=nil), want (false, DeadlineExceeded)", secondSession != nil)
	}
	if err := preCtx.Err(); err != nil {
		return fmt.Errorf("precheck deadline exceeded before release: %w", err)
	}
	select {
	case *firstRes = <-firstDone:
		*firstDoneRead = true
		return errors.New("first connect completed before acquire was released")
	default:
		return nil
	}
}

func demoGateContext(ctx context.Context, referer string) context.Context {
	uidStr := strconv.FormatInt(demoUID, 10)
	return xcontext.AppendToServerContext(
		ctx,
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxColor, demoColor,
		xcontext.CtxSID, "1",
		xcontext.CtxGateReferer, referer,
	)
}

func discardSend(out xnet.TunnelMessage) error {
	if resp, ok := out.(*intra.TunnelResponse); ok {
		handler.PutPlayerTunnelResponse(resp)
	}
	return nil
}

func bindOnlyInterceptor(tracker *ackTracker, repo *memoryUserRepo) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if info.FullMethod != intra.TunnelService_Tunnel_FullMethodName {
			return h(srv, ss)
		}
		return h(srv, &bindOnlyStream{ServerStream: ss, tracker: tracker, repo: repo})
	}
}

type bindOnlyStream struct {
	grpc.ServerStream
	tracker   *ackTracker
	repo      *memoryUserRepo
	recvCount atomic.Int32
}

func (s *bindOnlyStream) RecvMsg(m any) error {
	err := s.ServerStream.RecvMsg(m)
	if err != nil {
		return err
	}
	if s.recvCount.Add(1) > 1 {
		return status.Error(codes.PermissionDenied, "playerdemo tunnel is bind-only")
	}
	return nil
}

func (s *bindOnlyStream) SendMsg(m any) error {
	if err := s.ServerStream.SendMsg(m); err != nil {
		return err
	}
	resp, ok := m.(*intra.TunnelResponse)
	if !ok {
		return nil
	}
	env := resp.GetEnvelope()
	if env.GetBind() && env.GetRedirectBoot() == "" {
		s.tracker.record(ackRecord{
			uid:         resp.GetObj(),
			envUID:      env.GetUid(),
			session:     env.GetSession(),
			token:       ownership.TokenOf(env),
			at:          time.Now(),
			releaseSeen: s.repo.ReleaseCount(),
			heldAtAck:   s.repo.Held(),
		})
	}
	return nil
}

func stopGRPC(srv *grpc.Server, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.GracefulStop()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		srv.Stop()
		<-done
	}
}
