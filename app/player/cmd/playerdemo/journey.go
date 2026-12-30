package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	dev "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	inventoryCmd "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/storage"
	commands "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/system"
	devsvc "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/service"
	hero "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/biz"
	heroes "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	herosvc "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/service"
	plunder "github.com/go-pantheon/roma/app/player/internal/app/plunder/gate/domain"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	items "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storagesvc "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/service"
	system "github.com/go-pantheon/roma/app/player/internal/app/system/gate/biz"
	systemsvc "github.com/go-pantheon/roma/app/player/internal/app/system/gate/service"
	user "github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	usersvc "github.com/go-pantheon/roma/app/player/internal/app/user/gate/service"
	"github.com/go-pantheon/roma/app/player/internal/core"
	tunnels "github.com/go-pantheon/roma/app/player/internal/intra/service"
	db "github.com/go-pantheon/roma/gen/api/db/player/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/startup"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// Use the server's creation callbacks before the first Connect. Only the two
// time commands are needed on this private loopback listener.
func journeyRuntime(repo *memoryUserRepo) (*core.Manager, intra.TunnelServiceServer) {
	return journeyRuntimeWithSID(repo, startup.ServerID(startup.DefaultServerID))
}

func journeyRuntimeWithSID(repo *memoryUserRepo, sid startup.ServerID) (*core.Manager, intra.TunnelServiceServer) {
	log := slog.Default()
	users := domain.NewUserDomain(repo)
	mgr, _ := core.NewManagerWithSID(log, repo.node, users, sid)
	developer := dev.NewDevUseCase(mgr, log)
	commands.NewShowTimeCommander(developer)
	commands.NewChangeTimeCommander(developer)
	inventory := items.NewStorageDomain(log)
	inventoryCmd.NewAddItemCommander(developer, inventory)
	inventoryCmd.NewSubItemCommander(developer, inventory)
	inventoryCmd.NewAddPackCommander(developer, inventory)
	h := hero.NewHeroUseCase(mgr, log, heroes.NewHeroDomain(log), inventory)
	s := storage.NewStorageUseCase(mgr, log, inventory, plunder.NewPlunderDomain(log))
	clock := system.NewSystemUseCase(mgr, log)
	u := user.NewUserUseCase(mgr, users, inventory, log)
	svc := service.NewPlayerServices(devsvc.NewDevService(log, developer, nil), herosvc.NewHeroService(log, h),
		storagesvc.NewStorageService(log, s), systemsvc.NewSystemService(log, clock), usersvc.NewUserService(log, u))
	return mgr, tunnels.NewTunnelServiceWithSID(log, mgr, svc, sid)
}

type journeyServer struct {
	intra.UnimplementedTunnelServiceServer
	repo     *memoryUserRepo
	mu       sync.Mutex
	finished bool
	result   chan error
}

func (s *journeyServer) Tunnel(stream intra.TunnelService_TunnelServer) error {
	// Each connection gets a fresh manager only after the previous one drained.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return status.Error(codes.FailedPrecondition, "player journey ended")
	}
	if err := stream.Context().Err(); err != nil {
		return err
	}
	before := s.repo.Snapshot()
	mgr, tunnel := journeyRuntime(s.repo)
	streamErr := tunnel.Tunnel(stream)
	stopCtx, cancel := context.WithTimeout(context.Background(), managerStopBudget)
	defer cancel()
	err := mgr.Stop(stopCtx)
	after := s.repo.Snapshot()
	if err == nil {
		err = checkJourneyDrain(mgr, s.repo.node.Valid(), before, after)
	}
	if err == nil {
		err = s.checkSaved(after)
	}
	if err != nil || after.releases == 2 {
		s.finished = true
		s.result <- err
	}
	return errors.Join(streamErr, err)
}

func (s *journeyServer) checkSaved(after repoSnapshot) error {
	saved, err := savedUser(s.repo)
	if err != nil {
		return err
	}
	want := 30 * time.Minute
	if after.releases == 2 {
		want = 0
	}
	offset := saved.Modules["dev"].GetDev()
	if saved.Id != demoUID || saved.Version != after.version || saved.Modules["basic"].GetBasic().GetName() != "Nova17" ||
		offset == nil || time.Duration(offset.TimeOffset) != want {
		return fmt.Errorf("第 %d 次释放后的昵称、调时或版本不符", after.releases)
	}
	return nil
}

func checkJourneyDrain(mgr *core.Manager, valid bool, before, after repoSnapshot) error {
	r := mgr.DrainReport()
	if !r.Complete || r.Pending != 0 || r.Unknown != 0 || r.First != nil || !valid {
		return errors.New("玩家未正常排空")
	}
	if !after.exists || after.held || after.acquires != before.acquires+1 || after.releases != after.acquires ||
		after.lastToken != after.releaseToken || after.lastToken.Epoch != int64(after.acquires) ||
		after.lastToken.ActivationID == "" || after.lastToken.ActivationID == before.lastToken.ActivationID ||
		after.saves <= before.saves || after.version != int64(after.saves) {
		return fmt.Errorf("玩家存档未确认，获取 %d，保存 %d，释放 %d，版本 %d", after.acquires, after.saves, after.releases, after.version)
	}
	return nil
}

func serveJourney(ctx context.Context, out io.Writer) error {
	initProfile()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err = loadCatalog(filepath.Join(filepath.Dir(exe), "catalog")); err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	node := newLocalNode(rand.Text())
	s := &journeyServer{repo: newMemoryUserRepo(node, false), result: make(chan error, 1)}
	srv := grpc.NewServer()
	intra.RegisterTunnelServiceServer(srv, s)
	hs := health.NewServer()
	hs.SetServingStatus(playerServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, hs)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	defer stopGRPC(srv, grpcStopTimeout)
	if _, err = fmt.Fprintf(out, "READY %s %s\n", listener.Addr(), node.BootID()); err != nil {
		return err
	}
	select {
	case err = <-s.result:
		if err != nil {
			return err
		}
	case err = <-done:
		return errors.Join(errors.New("玩家服务提前退出"), err)
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(25 * time.Second):
		return errors.New("未收到两次玩家存档确认")
	}
	_, err = fmt.Fprintln(out, "SAVED 17 2")
	return err
}

func savedUser(repo *memoryUserRepo) (*db.UserProto, error) {
	doc, err := repo.Doc()
	if err != nil {
		return nil, err
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var saved db.UserProto
	if err := bson.Unmarshal(raw, &saved); err != nil {
		return nil, err
	}
	return &saved, nil
}
