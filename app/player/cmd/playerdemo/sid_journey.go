package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/core"
	db "github.com/go-pantheon/roma/gen/api/db/player/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	sidDemoUID                  = int64(1114368) // xid.BuildUID(17, 1)
	sidDemoName                 = "Nova73"
	sidDemoClientSID            = int64(7)
	sidDemoWrongServerSID       = int64(1)
	sidMismatchRejectionMessage = "invalid player server identity"
	sidProbeHeader              = "pantheon-probe"
	sidControlLineLimit         = 64
)

type sidRuntimeFactory func(*memoryUserRepo, startup.ServerID) (*core.Manager, intra.TunnelServiceServer)

func serveSIDJourney(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	sid, err := startup.ResolveServerID(os.LookupEnv)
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
	return runSIDJourneyServer(ctx, sid, stdin, stdout, journeyRuntimeWithSID)
}

func runSIDJourneyServer(ctx context.Context, sid startup.ServerID, stdin io.Reader, stdout io.Writer, newRuntime sidRuntimeFactory) error {
	if !sid.Valid() {
		return startup.ErrInvalidServerID
	}
	if newRuntime == nil {
		return errors.New("sid journey runtime is required")
	}
	initProfile()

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

	node := newLocalNode(rand.Text())
	repo := newMemoryUserRepoForUID(sidDemoUID, node, false)
	server := newSIDJourneyServer(sid, repo, newRuntime)

	grpcServer := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(playerServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, hs)
	intra.RegisterTunnelServiceServer(grpcServer, server)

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

type stopSignal struct {
	err error
}

func waitStopLine(r io.Reader) <-chan stopSignal {
	ch := make(chan stopSignal, 1)
	go func() {
		br := bufio.NewReaderSize(io.LimitReader(r, sidControlLineLimit), sidControlLineLimit)
		line, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				if line == "" {
					ch <- stopSignal{err: errors.New("stdin closed before STOP")}
					return
				}
				ch <- stopSignal{err: errors.New("unterminated stdin control line")}
				return
			}
			ch <- stopSignal{err: err}
			return
		}
		if line != "STOP\n" {
			ch <- stopSignal{err: errors.New("unexpected stdin control line, want STOP")}
			return
		}
		ch <- stopSignal{}
	}()
	return ch
}

type sidJourneyServer struct {
	intra.UnimplementedTunnelServiceServer
	sid        startup.ServerID
	repo       *memoryUserRepo
	newRuntime sidRuntimeFactory

	mu          sync.Mutex
	closed      bool
	activations []ownership.Token
	rejected    int
	firstErr    error
}

func newSIDJourneyServer(sid startup.ServerID, repo *memoryUserRepo, newRuntime sidRuntimeFactory) *sidJourneyServer {
	return &sidJourneyServer{
		sid:        sid,
		repo:       repo,
		newRuntime: newRuntime,
	}
}

func (s *sidJourneyServer) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *sidJourneyServer) recordErr(err error) {
	if err != nil && s.firstErr == nil {
		s.firstErr = err
	}
}

func (s *sidJourneyServer) Tunnel(stream intra.TunnelService_TunnelServer) error {
	// Each connection gets a fresh manager only after the previous one drained
	// and released ownership to persistence.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return status.Error(codes.Unavailable, "player sid journey stopped")
	}
	if err := stream.Context().Err(); err != nil {
		return err
	}

	before := s.repo.Snapshot()
	mgr, tunnel := s.newRuntime(s.repo, s.sid)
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
		if isExpectedWrongSIDRejection(stream.Context(), s.sid, streamErr) {
			s.rejected++
		}
		return streamErr
	}

	if err := checkSIDActivation(s.repo, s.sid, before, after); err != nil {
		s.recordErr(err)
		return errors.Join(streamErr, err)
	}
	s.activations = append(s.activations, after.lastToken)
	return streamErr
}

func (s *sidJourneyServer) verify() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true

	if s.firstErr != nil {
		return "", s.firstErr
	}
	if !s.repo.node.Valid() {
		return "", errors.New("玩家节点已退场")
	}

	snap := s.repo.Snapshot()
	if hasRepoActivity(snap) {
		if err := s.verifySavedLocked(snap); err != nil {
			return "", err
		}
		return fmt.Sprintf("SID_SAVED %d", s.sid.Int64()), nil
	}

	if s.rejected == 0 {
		return "", errors.New("未观测到玩家存档或下游拒绝")
	}
	return fmt.Sprintf("SID_REJECTED %d", s.sid.Int64()), nil
}

func (s *sidJourneyServer) verifySavedLocked(snap repoSnapshot) error {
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
		return fmt.Errorf("最终持久化状态异常，获取 %d，保存 %d，释放 %d，版本 %d", snap.acquires, snap.saves, snap.releases, snap.version)
	}
	return checkSIDSavedDoc(s.repo, s.sid, snap)
}

func repoChanged(before, after repoSnapshot) bool {
	return before.acquires != after.acquires ||
		before.saves != after.saves ||
		before.releases != after.releases ||
		before.version != after.version ||
		before.exists != after.exists ||
		before.held != after.held
}

func hasRepoActivity(snap repoSnapshot) bool {
	return snap.exists || snap.held || snap.acquires > 0 || snap.saves > 0 || snap.releases > 0 || snap.version > 0
}

func isSingleExactMetadata(md metadata.MD, key, want string) bool {
	vals := md.Get(key)
	return len(vals) == 1 && vals[0] == want
}

func isExpectedWrongSIDRejection(ctx context.Context, serverSID startup.ServerID, err error) bool {
	if serverSID.Int64() != sidDemoWrongServerSID {
		return false
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.PermissionDenied || st.Message() != sidMismatchRejectionMessage {
		return false
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok || len(md.Get(sidProbeHeader)) != 0 {
		return false
	}
	incomingSID, parseErr := ownership.ParseIncomingSID(ctx)
	if parseErr != nil || incomingSID != sidDemoClientSID {
		return false
	}
	uidStr := strconv.FormatInt(sidDemoUID, 10)
	gateStatusStr := strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10)
	if !isSingleExactMetadata(md, xcontext.CtxUID, uidStr) ||
		!isSingleExactMetadata(md, xcontext.CtxOID, uidStr) ||
		!isSingleExactMetadata(md, xcontext.CtxColor, demoColor) ||
		!isSingleExactMetadata(md, xcontext.CtxStatus, gateStatusStr) {
		return false
	}
	serverCtx := xcontext.TransferToServerContext(ctx)
	return life.IsGateContext(serverCtx) &&
		xcontext.Color(serverCtx) == demoColor &&
		xcontext.UIDOrZero(serverCtx) == sidDemoUID &&
		xcontext.OIDOrZero(serverCtx) == sidDemoUID
}

func checkSIDManagerDrain(mgr *core.Manager, valid bool, stopErr error) error {
	if stopErr != nil {
		return fmt.Errorf("玩家停机排空失败：%w", stopErr)
	}
	r := mgr.DrainReport()
	if !r.Complete || r.Pending != 0 || r.Unknown != 0 || r.First != nil || !valid {
		return errors.New("玩家未正常排空")
	}
	return nil
}

func checkSIDActivation(repo *memoryUserRepo, sid startup.ServerID, before, after repoSnapshot) error {
	if !after.exists || after.held || after.acquires != before.acquires+1 || after.releases != after.acquires ||
		after.lastToken != after.releaseToken || after.lastToken.Epoch != int64(after.acquires) ||
		after.lastToken.BootID != repo.node.BootID() ||
		after.lastToken.ActivationID == "" || after.lastToken.ActivationID == before.lastToken.ActivationID ||
		after.saves < before.saves || after.saves == 0 || after.version != int64(after.saves) {
		return fmt.Errorf("玩家存档未确认，获取 %d，保存 %d，释放 %d，版本 %d", after.acquires, after.saves, after.releases, after.version)
	}
	if after.acquires == 1 && after.saves <= before.saves {
		return errors.New("首次激活未产生持久化写入")
	}
	return checkSIDSavedDoc(repo, sid, after)
}

func checkSIDSavedDoc(repo *memoryUserRepo, sid startup.ServerID, snap repoSnapshot) error {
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
	if saved.Id != sidDemoUID || saved.Sid != sid.Int64() || saved.Version != snap.version ||
		saved.ServerVersion != profile.Version() || saved.Modules["basic"].GetBasic().GetName() != sidDemoName {
		return fmt.Errorf("第 %d 次释放后的持久化身份、SID、昵称或版本不符", snap.releases)
	}
	return nil
}
