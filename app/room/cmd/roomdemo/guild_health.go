package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhealth "github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/service"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	tunnels "github.com/go-pantheon/roma/app/room/internal/intra/service"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/space"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	guildHealthProbeInterval  = 20 * time.Millisecond
	guildHealthProbeTimeout   = 200 * time.Millisecond
	guildHealthProbeFreshness = 500 * time.Millisecond
	guildHealthConvergeLimit  = 5 * time.Second
)

type guildHealthStage int

const (
	guildHealthStageInitial guildHealthStage = iota
	guildHealthStageDegraded
	guildHealthStageRecovered
)

type stdinControl struct {
	line string
	eof  bool
	err  error
}

func startStdinControlReader(r io.Reader) <-chan stdinControl {
	ch := make(chan stdinControl, 4)
	go func() {
		defer close(ch)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				if errors.Is(err, io.EOF) {
					if line != "" {
						ch <- stdinControl{err: errors.New("unterminated stdin control line")}
						return
					}
					ch <- stdinControl{eof: true}
					return
				}
				ch <- stdinControl{err: err}
				return
			}
			if strings.ContainsRune(line, '\r') {
				ch <- stdinControl{err: errors.New("invalid CR in stdin control line")}
				return
			}
			ch <- stdinControl{line: strings.TrimSuffix(line, "\n")}
		}
	}()
	return ch
}

func checkHealthStatus(ctx context.Context, client *http.Client, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func waitForGuildHealthState(
	ctx context.Context,
	client *http.Client,
	healthBaseURL string,
	probeCount *atomic.Int64,
	minProbes int64,
	wantGuildStatus int,
	node *localNode,
) error {
	deadline := time.NewTimer(guildHealthConvergeLimit)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if probeCount.Load() >= minProbes {
			roomCode, roomErr := checkHealthStatus(ctx, client, healthBaseURL+"/readyz")
			guildCode, guildErr := checkHealthStatus(ctx, client, healthBaseURL+"/guild-readyz")
			if roomErr == nil && guildErr == nil && roomCode == http.StatusOK && guildCode == wantGuildStatus && node.Valid() {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for /guild-readyz=%d", wantGuildStatus)
		case <-ticker.C:
		}
	}
}

type guildHealthHTTP struct {
	baseURL  string
	errCh    chan error
	stop     func()
	stopGate func()
}

func startGuildHealthHTTP(ctx context.Context, node *localNode, gr *guild.Runtime) (*guildHealthHTTP, error) {
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	gateCtx, cancelGate := context.WithCancel(ctx)
	gateDone := make(chan struct{})
	go func() {
		defer close(gateDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-gateCtx.Done():
				return
			case <-ticker.C:
				gate.Refresh(gateCtx, func(context.Context) error { return nil })
			}
		}
	}()
	stopGate := sync.OnceFunc(func() {
		cancelGate()
		<-gateDone
	})

	srv := fhealth.NewServer("127.0.0.1:0")
	srv.HandleFunc("/readyz", gate.ReadyHTTP)
	srv.HandleFunc("/guild-readyz", gr.ReadyHTTP)
	u, err := srv.Endpoint()
	if err != nil {
		stopGate()
		return nil, err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	stopSrv := sync.OnceFunc(func() {
		sctx, cancel := context.WithTimeout(context.Background(), grpcStopTimeout)
		defer cancel()
		_ = srv.Stop(sctx)
	})
	return &guildHealthHTTP{
		baseURL:  strings.TrimRight(u.String(), "/"),
		errCh:    errCh,
		stop:     stopSrv,
		stopGate: stopGate,
	}, nil
}

func listenLoopbackGRPC(ctx context.Context, logger *slog.Logger, uc *biz.RoomUseCase, gr *guild.Runtime) (string, *grpc.Server, *health.Server, chan error, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, nil, err
	}
	addr := listener.Addr().String()
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 {
		_ = listener.Close()
		return "", nil, nil, nil, fmt.Errorf("invalid listen address %q", addr)
	}
	grpcServer := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(roomServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)

	svc := services.NewRoomServices(service.NewRoomService(uc))
	intra.RegisterTunnelServiceServer(grpcServer, tunnels.NewGuildTunnelService(logger, svc, uc, gr))

	serveErr := make(chan error, 1)
	go func() { serveErr <- grpcServer.Serve(listener) }()
	return addr, grpcServer, hs, serveErr, nil
}

func serveGuildHealth(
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

	var (
		probeOK    atomic.Bool
		probeCount atomic.Int64
	)
	probeOK.Store(true)
	probeFn := func(pctx context.Context) error {
		if err := pctx.Err(); err != nil {
			return err
		}
		probeCount.Add(1)
		if !probeOK.Load() {
			return errors.New("simulated guild dependency unavailable")
		}
		return nil
	}

	gr := guild.NewWithProbe(guildStore, node, probeFn, guild.HealthOptions{
		Interval:  guildHealthProbeInterval,
		Timeout:   guildHealthProbeTimeout,
		Freshness: guildHealthProbeFreshness,
		InitialOK: false,
	})
	var guildDrainOnce sync.Once
	var guildDrainErr error
	drainGuild := func() error {
		guildDrainOnce.Do(func() { guildDrainErr = gr.DrainResult() })
		return guildDrainErr
	}
	defer func() { _ = drainGuild() }()

	hh, err := startGuildHealthHTTP(ctx, node, gr)
	if err != nil {
		return err
	}
	defer hh.stopGate()
	defer hh.stop()

	httpClient := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	defer httpClient.CloseIdleConnections()

	if err := waitForGuildHealthState(ctx, httpClient, hh.baseURL, &probeCount, 1, http.StatusOK, node); err != nil {
		return fmt.Errorf("initial guild health convergence failed: %w", err)
	}

	addr, grpcServer, hs, serveErr, err := listenLoopbackGRPC(ctx, logger, uc, gr)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "READY %s %s\n", addr, node.BootID()); err != nil {
		hs.Shutdown()
		stopGRPC(grpcServer)
		return errors.Join(err, <-serveErr, uc.DrainResult(), drainGuild())
	}

	wait := waitForGuildHealthControls(
		ctx, httpClient, hh.baseURL, &probeOK, &probeCount, node,
		repo, guildStore, startStdinControlReader(stdin), serveErr, hh.errCh, stdout,
	)
	waitErr := finishGuildHealthServers(wait, grpcServer, hs, serveErr, hh, httpClient, uc, drainGuild)
	if waitErr != nil {
		return waitErr
	}
	if !node.Valid() {
		return errors.New("shared room node unexpectedly retired during guild health demo")
	}

	roomState, err := repo.Load(opts.roomID)
	if err != nil {
		return fmt.Errorf("room not saved: %w", err)
	}
	guildSnap, err := guildStore.Load(opts.roomID)
	if err != nil {
		return fmt.Errorf("guild not saved: %w", err)
	}
	if err := verifyGuildHealthSaved(opts.roomID, node.BootID(), roomState, repo.Held(), repo.Audit(), guildSnap, guildStore.Audit()); err != nil {
		return err
	}

	_, err = fmt.Fprintln(stdout, "GUILD_ROOM_OK")
	return err
}

func finishGuildHealthServers(
	wait guildHealthWaitResult,
	grpcServer *grpc.Server,
	hs *health.Server,
	serveErr <-chan error,
	hh *guildHealthHTTP,
	httpClient *http.Client,
	uc *biz.RoomUseCase,
	drainGuild func() error,
) error {
	waitErr := wait.err
	hs.Shutdown()
	if !wait.serveDone {
		stopGRPC(grpcServer)
		if err := <-serveErr; err != nil && waitErr == nil {
			waitErr = fmt.Errorf("grpc server failed: %w", err)
		}
	}
	drainErr := errors.Join(uc.DrainResult(), drainGuild())
	if waitErr == nil && drainErr == nil {
		code, err := checkHealthStatus(context.Background(), httpClient, hh.baseURL+"/guild-readyz")
		if err != nil {
			waitErr = fmt.Errorf("post-drain /guild-readyz check failed: %w", err)
		} else if code != http.StatusServiceUnavailable {
			waitErr = fmt.Errorf("post-drain /guild-readyz = %d, want 503", code)
		}
	}
	hh.stop()
	if !wait.healthDone {
		if err := <-hh.errCh; err != nil && !errors.Is(err, http.ErrServerClosed) && waitErr == nil {
			waitErr = fmt.Errorf("health server stop failed: %w", err)
		}
	}
	if waitErr != nil {
		return errors.Join(waitErr, drainErr)
	}
	if drainErr != nil {
		return fmt.Errorf("guild health drain failed: %w", drainErr)
	}
	return nil
}

func verifyGuildHealthSaved(
	id int64,
	bootID string,
	roomState space.State,
	roomHeld bool,
	roomAudit directoryAudit,
	guildSnap guildSnapshot,
	guildAudit guildStoreAudit,
) error {
	if roomHeld {
		return errors.New("room ownership still held after drain")
	}
	if roomState.ID != id || roomState.Closed || roomState.Version != 1 {
		return fmt.Errorf("unexpected guild-health saved room header: id=%d closed=%t version=%d",
			roomState.ID, roomState.Closed, roomState.Version)
	}
	if roomState.Owner != 17 || len(roomState.Members) != 1 || !roomState.Has(17) ||
		len(roomState.Requests) != 0 || len(roomState.Invitees) != 0 {
		return fmt.Errorf("unexpected guild-health saved room state: owner=%d members=%d requests=%d invitees=%d",
			roomState.Owner, len(roomState.Members), len(roomState.Requests), len(roomState.Invitees))
	}
	if len(roomAudit.Acquires) != 1 || len(roomAudit.Releases) != 1 {
		return fmt.Errorf("unexpected guild-health room lifecycle counts: acquires=%d releases=%d",
			len(roomAudit.Acquires), len(roomAudit.Releases))
	}
	if err := verifyGuildSaved(id, bootID, guildSnap, guildAudit, roomAudit); err != nil {
		return err
	}
	if guildSnap.Version != 1 || len(guildAudit.Acquires) != 1 || len(guildAudit.Saves) != 1 || len(guildAudit.Releases) != 1 {
		return fmt.Errorf("unexpected guild-health guild persistence counts: version=%d acquires=%d saves=%d releases=%d",
			guildSnap.Version, len(guildAudit.Acquires), len(guildAudit.Saves), len(guildAudit.Releases))
	}
	var persisted struct {
		Leader  int64 `bson:"leader"`
		Members []struct {
			UID int64 `bson:"uid"`
			SID int64 `bson:"sid"`
		} `bson:"members"`
		Applicants []struct {
			UID int64 `bson:"uid"`
			SID int64 `bson:"sid"`
		} `bson:"applicants"`
	}
	if err := bson.Unmarshal(guildSnap.Raw, &persisted); err != nil {
		return fmt.Errorf("decode guild-health snapshot: %w", err)
	}
	if persisted.Leader != 17 || len(persisted.Members) != 1 || persisted.Members[0].UID != 17 || persisted.Members[0].SID <= 0 || len(persisted.Applicants) != 0 {
		return fmt.Errorf("unexpected guild-health saved guild state: leader=%d members=%d applicants=%d",
			persisted.Leader, len(persisted.Members), len(persisted.Applicants))
	}
	return nil
}

type guildHealthWaitResult struct {
	serveDone  bool
	healthDone bool
	err        error
}

func handleGuildHealthControl(
	ctx context.Context,
	ctrl stdinControl,
	stage *guildHealthStage,
	httpClient *http.Client,
	healthBase string,
	probeOK *atomic.Bool,
	probeCount *atomic.Int64,
	node *localNode,
	stdout io.Writer,
) (bool, error) {
	if ctrl.err != nil {
		return true, ctrl.err
	}
	if ctrl.eof {
		if *stage != guildHealthStageRecovered {
			return true, errors.New("stdin closed before PROBE_DOWN and PROBE_UP completed")
		}
		return true, nil
	}
	switch ctrl.line {
	case "PROBE_DOWN":
		if *stage != guildHealthStageInitial {
			return true, errors.New("unexpected PROBE_DOWN order")
		}
		probeOK.Store(false)
		before := probeCount.Load()
		if err := waitForGuildHealthState(ctx, httpClient, healthBase, probeCount, before+1, http.StatusServiceUnavailable, node); err != nil {
			return true, err
		}
		if _, err := fmt.Fprintln(stdout, "DEGRADED"); err != nil {
			return true, err
		}
		*stage = guildHealthStageDegraded
		return false, nil
	case "PROBE_UP":
		if *stage != guildHealthStageDegraded {
			return true, errors.New("unexpected PROBE_UP order")
		}
		probeOK.Store(true)
		before := probeCount.Load()
		if err := waitForGuildHealthState(ctx, httpClient, healthBase, probeCount, before+1, http.StatusOK, node); err != nil {
			return true, err
		}
		if _, err := fmt.Fprintln(stdout, "RECOVERED"); err != nil {
			return true, err
		}
		*stage = guildHealthStageRecovered
		return false, nil
	default:
		return true, fmt.Errorf("unexpected guild health control command %q", ctrl.line)
	}
}

func waitForGuildHealthControls(
	ctx context.Context,
	httpClient *http.Client,
	healthBase string,
	probeOK *atomic.Bool,
	probeCount *atomic.Int64,
	node *localNode,
	repo *memoryDirectory,
	guildStore *memoryGuildStore,
	ctrlCh <-chan stdinControl,
	serveErr <-chan error,
	healthErr <-chan error,
	stdout io.Writer,
) guildHealthWaitResult {
	var (
		res   guildHealthWaitResult
		stage = guildHealthStageInitial
	)
	for {
		select {
		case ctrl, ok := <-ctrlCh:
			if !ok {
				ctrl = stdinControl{eof: true}
			}
			done, err := handleGuildHealthControl(ctx, ctrl, &stage, httpClient, healthBase, probeOK, probeCount, node, stdout)
			if done {
				res.err = err
				return res
			}
		case err := <-guildStore.ReleaseErr():
			res.err = fmt.Errorf("guild release failed: %w", err)
			return res
		case err := <-repo.ReleaseErr():
			res.err = fmt.Errorf("room release failed: %w", err)
			return res
		case err := <-serveErr:
			res.serveDone = true
			if err != nil {
				res.err = fmt.Errorf("grpc server failed: %w", err)
			} else {
				res.err = errors.New("grpc server stopped unexpectedly")
			}
			return res
		case err := <-healthErr:
			res.healthDone = true
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				res.err = fmt.Errorf("health server failed: %w", err)
			} else {
				res.err = errors.New("health server stopped unexpectedly")
			}
			return res
		case <-ctx.Done():
			res.err = ctx.Err()
			return res
		}
	}
}
