package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	intraservice "github.com/go-pantheon/roma/app/player/internal/intra/service"
	db "github.com/go-pantheon/roma/gen/api/db/player/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

const (
	multiSIDDemoFirst     = int64(1)
	multiSIDDemoSecond    = int64(7)
	multiSIDDemoNameOne   = "NovaOne"
	multiSIDDemoNameSeven = "NovaSeven"
)

type multiSIDConfig struct {
	target            startup.StorageTarget
	sources           crossprofile.ProfileSources
	wantName          string
	expectProfileRead bool
}

type multiSIDProfileServiceFactory func(repo *memoryUserRepo, cfg multiSIDConfig) (intra.CrossServerProfileServiceServer, error)

func resolveMultiSIDConfig(lookup func(string) (string, bool)) (multiSIDConfig, error) {
	target, err := startup.ResolveStorageTarget(lookup)
	if err != nil {
		return multiSIDConfig{}, err
	}
	if !target.MultiSID {
		return multiSIDConfig{}, errors.New("--multi-sid requires PANTHEON_MULTI_SID=1")
	}
	var (
		wantName          string
		expectProfileRead bool
	)
	switch target.SID.Int64() {
	case multiSIDDemoFirst:
		wantName = multiSIDDemoNameOne
	case multiSIDDemoSecond:
		wantName = multiSIDDemoNameSeven
		expectProfileRead = true
	default:
		return multiSIDConfig{}, fmt.Errorf("--multi-sid requires PANTHEON_SID=%d or %d", multiSIDDemoFirst, multiSIDDemoSecond)
	}
	sources, err := crossprofile.ResolveProfileSources(lookup, target.SID, target.MultiSID)
	if err != nil {
		return multiSIDConfig{}, err
	}
	return multiSIDConfig{
		target:            target,
		sources:           sources,
		wantName:          wantName,
		expectProfileRead: expectProfileRead,
	}, nil
}

type memoryProfileReader struct {
	repo     *memoryUserRepo
	localSID startup.ServerID
}

func (r *memoryProfileReader) ReadCommittedName(ctx context.Context, uid int64) (string, error) {
	if r == nil || r.repo == nil {
		return "", errors.New("multi-sid profile reader unavailable")
	}
	raw, err := r.repo.ReadRaw(ctx, uid)
	if errors.Is(err, ownership.ErrMissing) {
		return "", crossprofile.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return crossprofile.ParseCommittedName(raw, uid, r.localSID)
}

func defaultMultiSIDProfileServiceFactory(repo *memoryUserRepo, cfg multiSIDConfig) (intra.CrossServerProfileServiceServer, error) {
	if repo == nil {
		return nil, errors.New("multi-sid profile repo is required")
	}
	reader := &memoryProfileReader{
		repo:     repo,
		localSID: cfg.target.SID,
	}
	return intraservice.NewCrossServerProfileServiceWithColor(reader, cfg.sources, demoColor)
}

func serveMultiSID(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	cfg, err := resolveMultiSIDConfig(os.LookupEnv)
	if err != nil {
		return err
	}
	initProfile()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err = loadCatalog(filepath.Join(filepath.Dir(exe), "catalog")); err != nil {
		return err
	}
	return runMultiSIDServer(ctx, cfg, stdin, stdout, journeyRuntimeWithSID, defaultMultiSIDProfileServiceFactory)
}

func runMultiSIDServer(
	ctx context.Context,
	cfg multiSIDConfig,
	stdin io.Reader,
	stdout io.Writer,
	newRuntime sidRuntimeFactory,
	newProfileService multiSIDProfileServiceFactory,
) error {
	if !cfg.target.MultiSID || !cfg.target.SID.Valid() || cfg.wantName == "" {
		return errors.New("invalid multi-sid demo configuration")
	}
	if newRuntime == nil {
		return errors.New("multi-sid tunnel runtime is required")
	}
	if newProfileService == nil {
		return errors.New("multi-sid cross-server profile service factory is required")
	}
	initProfile()

	node := newLocalNode(rand.Text())
	repo := newMemoryUserRepoForUID(sidDemoUID, node, false)
	profileSvc, err := newProfileService(repo, cfg)
	if err != nil {
		return err
	}
	if profileSvc == nil {
		return errors.New("multi-sid cross-server profile service is required")
	}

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

	server := newMultiSIDServer(cfg, repo, newRuntime, profileSvc)

	grpcServer := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(playerServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)
	intra.RegisterTunnelServiceServer(grpcServer, server)
	intra.RegisterCrossServerProfileServiceServer(grpcServer, server)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(listener)
	}()

	if _, err := fmt.Fprintf(stdout, "READY %s %s\n", addr, node.BootID()); err != nil {
		hs.Shutdown()
		stopGRPC(grpcServer, grpcStopTimeout)
		server.close()
		return errors.Join(err, <-serveErr)
	}

	stopCh := waitStopLine(stdin)
	var waitErr error
	var serveDone bool
	select {
	case sig := <-stopCh:
		waitErr = sig.err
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
		stopGRPC(grpcServer, managerStopBudget)
		if err := <-serveErr; err != nil && waitErr == nil {
			waitErr = fmt.Errorf("grpc server stop failed: %w", err)
		}
	}

	if waitErr != nil {
		server.close()
		return waitErr
	}

	line, err := server.verify()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, line)
	return err
}

type multiSIDServer struct {
	intra.UnimplementedTunnelServiceServer
	intra.UnimplementedCrossServerProfileServiceServer

	cfg        multiSIDConfig
	repo       *memoryUserRepo
	newRuntime sidRuntimeFactory
	profileSvc intra.CrossServerProfileServiceServer

	// tunnelMu serializes Tunnel stream activations only; ReadCrossServerSelfProfile
	// never acquires it so read-only unary queries run concurrently while a Tunnel is live.
	tunnelMu sync.Mutex

	stateMu          sync.Mutex
	closed           bool
	activations      []ownership.Token
	profileCalls     int
	profileSucceeded int
	profileRejected  int
	lastProfileSID   int64
	lastProfileName  string
	firstErr         error
}

func newMultiSIDServer(
	cfg multiSIDConfig,
	repo *memoryUserRepo,
	newRuntime sidRuntimeFactory,
	profileSvc intra.CrossServerProfileServiceServer,
) *multiSIDServer {
	return &multiSIDServer{
		cfg:        cfg,
		repo:       repo,
		newRuntime: newRuntime,
		profileSvc: profileSvc,
	}
}

func (s *multiSIDServer) close() {
	s.stateMu.Lock()
	s.closed = true
	s.stateMu.Unlock()
}

func (s *multiSIDServer) isClosed() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.closed
}

func (s *multiSIDServer) recordErr(err error) {
	if err == nil {
		return
	}
	s.stateMu.Lock()
	if s.firstErr == nil {
		s.firstErr = err
	}
	s.stateMu.Unlock()
}

func (s *multiSIDServer) Tunnel(stream intra.TunnelService_TunnelServer) error {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	if s.isClosed() {
		return status.Error(codes.Unavailable, "player multi-sid journey stopped")
	}
	if err := stream.Context().Err(); err != nil {
		return err
	}

	before := s.repo.Snapshot()
	mgr, tunnel := s.newRuntime(s.repo, s.cfg.target.SID)
	streamErr := tunnel.Tunnel(stream)

	stopCtx, cancel := context.WithTimeout(context.Background(), managerStopBudget)
	stopErr := mgr.Stop(stopCtx)
	cancel()

	after := s.repo.Snapshot()
	if err := checkSIDManagerDrain(mgr, s.repo.node.Valid(), stopErr); err != nil {
		s.recordErr(err)
		return errors.Join(streamErr, err)
	}

	if !repoChanged(before, after) {
		return streamErr
	}

	if err := checkMultiSIDActivation(s.repo, s.cfg, before, after); err != nil {
		s.recordErr(err)
		return errors.Join(streamErr, err)
	}
	s.stateMu.Lock()
	s.activations = append(s.activations, after.lastToken)
	s.stateMu.Unlock()
	return streamErr
}

func (s *multiSIDServer) ReadCrossServerSelfProfile(
	ctx context.Context,
	req *intra.ReadCrossServerSelfProfileRequest,
) (*intra.ReadCrossServerSelfProfileResponse, error) {
	if s.isClosed() {
		return nil, status.Error(codes.Unavailable, "player multi-sid journey stopped")
	}
	if s.profileSvc == nil {
		return nil, status.Error(codes.Unimplemented, "cross-server profile service unavailable")
	}

	resp, err := s.profileSvc.ReadCrossServerSelfProfile(ctx, req)

	s.stateMu.Lock()
	s.profileCalls++
	if err != nil {
		s.profileRejected++
	} else {
		s.profileSucceeded++
		if resp == nil || resp.GetSid() != s.cfg.target.SID.Int64() || resp.GetName() != s.cfg.wantName {
			if s.firstErr == nil {
				s.firstErr = fmt.Errorf("跨服资料回包不符，期望 sid=%d name=%q，实际 sid=%d name=%q",
					s.cfg.target.SID.Int64(), s.cfg.wantName, resp.GetSid(), resp.GetName())
			}
		} else {
			s.lastProfileSID = resp.GetSid()
			s.lastProfileName = resp.GetName()
		}
	}
	s.stateMu.Unlock()

	return resp, err
}

func (s *multiSIDServer) verify() (string, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.closed = true

	if s.firstErr != nil {
		return "", s.firstErr
	}
	if !s.repo.node.Valid() {
		return "", errors.New("玩家节点已退场")
	}

	snap := s.repo.Snapshot()
	if err := s.verifySavedLocked(snap); err != nil {
		return "", err
	}
	if err := s.verifyProfileReadsLocked(snap); err != nil {
		return "", err
	}
	return fmt.Sprintf("MULTI_SID_SAVED %d", s.cfg.target.SID.Int64()), nil
}

func (s *multiSIDServer) verifySavedLocked(snap repoSnapshot) error {
	if len(s.activations) != 2 {
		return fmt.Errorf("玩家独立激活次数不符，期望 2，实际 %d", len(s.activations))
	}
	bootID := s.repo.node.BootID()
	first, second := s.activations[0], s.activations[1]
	if first.Epoch != 1 || second.Epoch != 2 ||
		first.BootID != bootID || second.BootID != bootID ||
		first.ActivationID == "" || second.ActivationID == "" ||
		first.ActivationID == second.ActivationID {
		return errors.New("两次独立激活写权记录不符")
	}
	if !snap.exists || snap.held || snap.acquires != 2 || snap.releases != 2 ||
		snap.saves == 0 || snap.version != int64(snap.saves) ||
		snap.lastToken != second || snap.releaseToken != second {
		return fmt.Errorf("最终持久化状态异常，获取 %d，保存 %d，释放 %d，版本 %d",
			snap.acquires, snap.saves, snap.releases, snap.version)
	}
	return checkMultiSIDSavedDoc(s.repo, s.cfg, snap)
}

func (s *multiSIDServer) verifyProfileReadsLocked(snap repoSnapshot) error {
	if s.cfg.expectProfileRead {
		if s.profileSucceeded == 0 || snap.profileReads == 0 {
			return fmt.Errorf("未观测到实际跨服只读查询，rpc成功=%d，存储读=%d", s.profileSucceeded, snap.profileReads)
		}
		if s.lastProfileSID != s.cfg.target.SID.Int64() || s.lastProfileName != s.cfg.wantName {
			return fmt.Errorf("跨服只读查询结果不符，sid=%d name=%q", s.lastProfileSID, s.lastProfileName)
		}
		return nil
	}
	if s.profileSucceeded != 0 || snap.profileReads != 0 {
		return fmt.Errorf("非目标服出现意外跨服只读查询，rpc成功=%d，存储读=%d", s.profileSucceeded, snap.profileReads)
	}
	return nil
}

func checkMultiSIDActivation(repo *memoryUserRepo, cfg multiSIDConfig, before, after repoSnapshot) error {
	if !after.exists || after.held || after.acquires != before.acquires+1 || after.releases != after.acquires ||
		after.lastToken != after.releaseToken || after.lastToken.Epoch != int64(after.acquires) ||
		after.lastToken.BootID != repo.node.BootID() ||
		after.lastToken.ActivationID == "" || after.lastToken.ActivationID == before.lastToken.ActivationID ||
		after.saves < before.saves || after.saves == 0 || after.version != int64(after.saves) {
		return fmt.Errorf("玩家存档未确认，获取 %d，保存 %d，释放 %d，版本 %d",
			after.acquires, after.saves, after.releases, after.version)
	}
	if after.acquires == 1 && after.saves <= before.saves {
		return errors.New("首次激活未产生持久化写入")
	}
	return checkMultiSIDSavedDoc(repo, cfg, after)
}

func checkMultiSIDSavedDoc(repo *memoryUserRepo, cfg multiSIDConfig, snap repoSnapshot) error {
	doc, err := repo.Doc()
	if err != nil {
		return err
	}
	initializing, ok := doc["initializing"].(bool)
	if !ok || initializing {
		return errors.New("玩家持久化文档仍处于初始化状态")
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	var saved db.UserProto
	if err := bson.Unmarshal(raw, &saved); err != nil {
		return err
	}
	if saved.Id != sidDemoUID || saved.Sid != cfg.target.SID.Int64() || saved.Version != snap.version ||
		saved.ServerVersion != profile.Version() || saved.Modules["basic"].GetBasic().GetName() != cfg.wantName {
		return fmt.Errorf("第 %d 次释放后的持久化身份、SID、昵称或版本不符", snap.releases)
	}
	return nil
}
