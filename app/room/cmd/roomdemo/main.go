package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/service"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	tunnels "github.com/go-pantheon/roma/app/room/internal/intra/service"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	roomServiceName = "roma.room.service"
	demoColor       = "blue"
	grpcStopTimeout = 3 * time.Second
)

var profileOnce sync.Once

func initProfile() {
	profileOnce.Do(func() {
		profile.Init(roomServiceName, profile.ProfileDev, demoColor, 1, "demo", "roma-room")
	})
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "roma-room:", err)
		os.Exit(1)
	}
}

type options struct {
	roomID      int64
	idle        bool
	guild       bool
	guildHealth bool
	mercury     bool
}

func parseOptions(args []string, stderr io.Writer) (options, error) {
	flags := flag.NewFlagSet("roma-room", flag.ContinueOnError)
	flags.SetOutput(stderr)
	raw := flags.String("room", "", "正整数房间 ID")
	idle := flags.Bool("idle", false, "等待首次空闲释放并核验第二代重新激活")
	guildMode := flags.Bool("guild", false, "运行公会独立演示后端（固定 ID 72）")
	guildHealthMode := flags.Bool("guild-health", false, "运行公会专库独立健康与降级恢复演示后端（固定 ID 72）")
	mercuryMode := flags.Bool("mercury", false, "运行正式 Mercury 公告与公会四操作独立演示")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	set := make(map[string]bool, 5)
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })

	const usage = "用法: roma-room (--room 正整数 [--idle] | --guild | --guild-health | --mercury)"
	if opts, handled, err := parseStandaloneMode(set, *guildMode, *guildHealthMode, *mercuryMode, flags.NArg(), usage); handled {
		return opts, err
	}
	id, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != *raw || flags.NArg() != 0 {
		return options{}, errors.New(usage)
	}
	return options{roomID: id, idle: *idle}, nil
}

func parseStandaloneMode(set map[string]bool, guildMode, guildHealthMode, mercuryMode bool, nArg int, usage string) (options, bool, error) {
	if !set["guild"] && !set["guild-health"] && !set["mercury"] {
		return options{}, false, nil
	}
	if len(set) != 1 || nArg != 0 {
		return options{}, true, errors.New(usage)
	}
	switch {
	case mercuryMode:
		return options{roomID: guildDemoID, mercury: true}, true, nil
	case guildHealthMode:
		return options{roomID: guildDemoID, guildHealth: true}, true, nil
	case guildMode:
		return options{roomID: guildDemoID, guild: true}, true, nil
	default:
		return options{}, true, errors.New(usage)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts, err := parseOptions(args, stderr)
	if err != nil {
		return err
	}
	if opts.mercury {
		return runMercuryDemo(ctx, stdin, stdout, stderr)
	}
	node := newLocalNode(rand.Text())
	repo := newMemoryDirectory(opts.roomID, node)
	if opts.guildHealth {
		guildStore := newMemoryGuildStore(opts.roomID, node)
		return serveGuildHealth(ctx, opts, node, repo, guildStore, stdin, stdout, stderr)
	}
	if opts.guild {
		guildStore := newMemoryGuildStore(opts.roomID, node)
		return serveGuild(ctx, opts, node, repo, guildStore, stdin, stdout, stderr)
	}
	return serve(ctx, opts, node, repo, stdin, stdout, stderr)
}

func serve(ctx context.Context, opts options, node *localNode, repo *memoryDirectory, stdin io.Reader, stdout, stderr io.Writer) error {
	initProfile()
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	uc, drain := biz.NewRoomUseCase(repo, node)
	defer drain()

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

	grpcServer := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(roomServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)

	svc := services.NewRoomServices(service.NewRoomService(uc))
	intra.RegisterTunnelServiceServer(grpcServer, tunnels.NewTunnelService(logger, svc, uc))

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(listener)
	}()

	if _, err := fmt.Fprintf(stdout, "READY %s %s\n", addr, node.BootID()); err != nil {
		hs.Shutdown()
		stopGRPC(grpcServer)
		return errors.Join(err, <-serveErr, uc.DrainResult())
	}

	eof := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stdin)
		eof <- err
	}()

	wait := waitForShutdown(ctx, opts, node.BootID(), repo, eof, serveErr, stdout)
	waitErr := wait.err

	hs.Shutdown()
	if !wait.serveDone {
		stopGRPC(grpcServer)
		if err := <-serveErr; err != nil && waitErr == nil {
			waitErr = fmt.Errorf("grpc server stop failed: %w", err)
		}
	}

	drainErr := uc.DrainResult()
	if waitErr != nil {
		return errors.Join(waitErr, drainErr)
	}
	if drainErr != nil {
		return fmt.Errorf("room drain failed: %w", drainErr)
	}

	state, err := repo.Load(opts.roomID)
	if err != nil {
		return fmt.Errorf("room not saved: %w", err)
	}
	if opts.idle {
		if err := verifyIdleLifecycle(opts.roomID, node.BootID(), wait.firstIdle, wait.idleEmitted, repo.Audit(), state); err != nil {
			return err
		}
	} else if err := verifySaved(opts.roomID, state, repo.Held()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "SAVED %d %d\n", state.ID, state.Version)
	return err
}

func serveGuild(
	ctx context.Context,
	opts options,
	node *localNode,
	repo *memoryDirectory,
	guildStore *memoryGuildStore,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	initProfile()
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	uc, drainRoom := biz.NewRoomUseCase(repo, node)
	defer drainRoom()

	gr := guild.New(guildStore, node)
	var guildDrainOnce sync.Once
	var guildDrainErr error
	drainGuild := func() error {
		guildDrainOnce.Do(func() {
			guildDrainErr = gr.DrainResult()
		})
		return guildDrainErr
	}
	defer func() { _ = drainGuild() }()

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

	grpcServer := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(roomServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)

	svc := services.NewRoomServices(service.NewRoomService(uc))
	intra.RegisterTunnelServiceServer(grpcServer, tunnels.NewGuildTunnelService(logger, svc, uc, gr))

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(listener)
	}()

	if _, err := fmt.Fprintf(stdout, "READY %s %s\n", addr, node.BootID()); err != nil {
		hs.Shutdown()
		stopGRPC(grpcServer)
		return errors.Join(err, <-serveErr, uc.DrainResult(), drainGuild())
	}

	eof := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stdin)
		eof <- err
	}()

	wait := waitForGuildShutdown(ctx, opts.roomID, node.BootID(), repo, guildStore, eof, serveErr, stdout)
	waitErr := wait.err

	hs.Shutdown()
	if !wait.serveDone {
		stopGRPC(grpcServer)
		if err := <-serveErr; err != nil && waitErr == nil {
			waitErr = fmt.Errorf("grpc server stop failed: %w", err)
		}
	}

	drainErr := errors.Join(uc.DrainResult(), drainGuild())
	if waitErr != nil {
		return errors.Join(waitErr, drainErr)
	}
	if drainErr != nil {
		return fmt.Errorf("guild drain failed: %w", drainErr)
	}

	snap, err := guildStore.Load(opts.roomID)
	if err != nil {
		return fmt.Errorf("guild not saved: %w", err)
	}
	if err := verifyGuildSaved(opts.roomID, node.BootID(), snap, guildStore.Audit(), repo.Audit()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "GUILD_SAVED %d\n", snap.Version)
	return err
}

func waitForGuildShutdown(
	ctx context.Context,
	guildID int64,
	bootID string,
	repo *memoryDirectory,
	guildStore *memoryGuildStore,
	eof <-chan error,
	serveErr <-chan error,
	stdout io.Writer,
) waitResult {
	var res waitResult
	for {
		select {
		case ev := <-guildStore.Releases():
			if err := verifyGuildRelease(guildID, bootID, ev); err != nil {
				res.err = fmt.Errorf("invalid guild idle release: %w", err)
				return res
			}
			if ev.Version > 0 {
				if _, err := fmt.Fprintf(stdout, "GUILD_IDLE %d\n", ev.Version); err != nil {
					res.err = err
					return res
				}
			}
		case err := <-guildStore.ReleaseErr():
			res.err = fmt.Errorf("guild idle release failed: %w", err)
			return res
		case err := <-repo.ReleaseErr():
			res.err = fmt.Errorf("room idle release failed: %w", err)
			return res
		case err := <-eof:
			res.err = err
			return res
		case err := <-serveErr:
			res.serveDone = true
			if err != nil {
				res.err = fmt.Errorf("grpc server failed: %w", err)
			} else {
				res.err = errors.New("grpc server stopped unexpectedly")
			}
			return res
		case <-ctx.Done():
			res.err = ctx.Err()
			return res
		}
	}
}

type waitResult struct {
	firstIdle   releaseEvent
	idleEmitted bool
	serveDone   bool
	err         error
}

func waitForShutdown(
	ctx context.Context,
	opts options,
	bootID string,
	repo *memoryDirectory,
	eof <-chan error,
	serveErr <-chan error,
	stdout io.Writer,
) waitResult {
	var (
		res      waitResult
		idleCh   <-chan releaseEvent
		relErrCh <-chan error
	)
	if opts.idle {
		idleCh = repo.FirstRelease()
		relErrCh = repo.ReleaseErr()
	}
	for {
		select {
		case ev := <-idleCh:
			if err := verifyIdleRelease(opts.roomID, bootID, ev); err != nil {
				res.err = fmt.Errorf("invalid idle release: %w", err)
				return res
			}
			if _, err := fmt.Fprintf(stdout, "IDLE %d %d %d\n", ev.ID, ev.Epoch, ev.Version); err != nil {
				res.err = err
				return res
			}
			res.firstIdle = ev
			res.idleEmitted = true
			idleCh = nil
		case err := <-relErrCh:
			res.err = fmt.Errorf("room idle release failed: %w", err)
			return res
		case err := <-eof:
			res.err = err
			return res
		case err := <-serveErr:
			res.serveDone = true
			if err != nil {
				res.err = fmt.Errorf("grpc server failed: %w", err)
			} else {
				res.err = errors.New("grpc server stopped unexpectedly")
			}
			return res
		case <-ctx.Done():
			res.err = ctx.Err()
			return res
		}
	}
}

func stopGRPC(srv *grpc.Server) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.GracefulStop()
	}()
	timer := time.NewTimer(grpcStopTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		srv.Stop()
		<-done
	}
}
