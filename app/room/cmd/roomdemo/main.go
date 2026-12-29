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

func parseRoomID(args []string, stderr io.Writer) (int64, error) {
	flags := flag.NewFlagSet("roma-room", flag.ContinueOnError)
	flags.SetOutput(stderr)
	raw := flags.String("room", "", "正整数房间 ID")
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != *raw || flags.NArg() != 0 {
		return 0, errors.New("用法: roma-room --room 正整数")
	}
	return id, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	roomID, err := parseRoomID(args, stderr)
	if err != nil {
		return err
	}
	node := newLocalNode(rand.Text())
	repo := newMemoryDirectory(roomID, node)
	return serve(ctx, roomID, node, repo, stdin, stdout, stderr)
}

func serve(ctx context.Context, roomID int64, node *localNode, repo *memoryDirectory, stdin io.Reader, stdout, stderr io.Writer) error {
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
		stopGRPC(grpcServer, grpcStopTimeout)
		return errors.Join(err, <-serveErr, uc.DrainResult())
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

	drainErr := uc.DrainResult()
	if waitErr != nil {
		return errors.Join(waitErr, drainErr)
	}
	if drainErr != nil {
		return fmt.Errorf("room drain failed: %w", drainErr)
	}

	state, err := repo.Load(roomID)
	if err != nil {
		return fmt.Errorf("room not saved: %w", err)
	}
	if err := verifySaved(roomID, state, repo.Held()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "SAVED %d %d\n", state.ID, state.Version)
	return err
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
