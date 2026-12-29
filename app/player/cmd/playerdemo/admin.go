package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	catalogbiz "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/biz"
	catalogreg "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/registry"
	catalogsvc "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/service"
	storagereg "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/registry"
	storagesvc "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/service"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	"github.com/go-pantheon/roma/app/player/internal/server"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	catalog "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
	inventory "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func runAdmin(ctx context.Context, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	node := newLocalNode(rand.Text())
	repo := newMemoryUserRepo(node, false)
	mgr, _ := core.NewManager(slog.Default(), node, domain.NewUserDomain(repo), nil)
	err := adminSession(ctx, mgr, node, out)
	stopCtx, stop := context.WithTimeout(context.Background(), managerStopBudget)
	defer stop()
	if err = errors.Join(err, mgr.Stop(stopCtx), ctx.Err()); err != nil {
		return err
	}
	if err = checkRelease(node, repoSnapshot{}, repo.Snapshot()); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "ADMIN OK")
	return err
}

func adminSession(ctx context.Context, mgr *core.Manager, node ownership.Node, out io.Writer) (err error) {
	log := slog.Default()
	reg := &registry.AdminRegistrars{Rgs: []registry.Registrar{
		catalogreg.NewGamedataRegistrar(catalogsvc.NewGamedataAdmin(log, catalogbiz.NewGamedataUseCase(mgr, log))),
		storagereg.NewStorageRegistrar(storagesvc.NewStorageAdmin()),
	}}
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	srv := server.NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, log, filter.NewGrpcFilter(mgr), &registry.ServiceRegistrars{}, reg, node, gate)
	listener := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	defer func() { err = errors.Join(err, srv.Stop(ctx), <-done) }()
	conn, err := grpc.NewClient("passthrough:///player",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(c context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(c)
		}))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	caller := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "4")
	list, err := catalog.NewGamedataAdminClient(conn).GetItemList(caller, &catalog.GetItemListRequest{})
	if err != nil {
		return err
	}
	if len(list.Items) == 0 || len(list.Packs) == 0 {
		return errors.New("物品配置为空")
	}
	if _, err = fmt.Fprintf(out, "配置中有 %d 种道具、%d 种礼包。\n", len(list.Items), len(list.Packs)); err != nil {
		return err
	}
	s, err := mgr.Connect(demoGateContext(ctx, "admin"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return err
	}
	defer s.Close()
	if err = grantOnce(s); err != nil {
		return err
	}
	before, err := itemBalance(s, 1)
	if err != nil {
		return err
	}
	if before != 1 {
		return fmt.Errorf("玩家 17 的初始道具余额应为 1，实际为 %d", before)
	}
	_, err = inventory.NewStorageAdminClient(conn).AddItem(caller, &inventory.AddItemRequest{Id: demoUID, Items: map[int64]uint64{1: 1}})
	if status.Code(err) != codes.Unimplemented {
		return fmt.Errorf("管理接口未明确拒绝发放，返回 %s", status.Code(err))
	}
	after, err := itemBalance(s, 1)
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("拒绝发放后余额从 %d 变为 %d", before, after)
	}
	_, err = fmt.Fprintf(out, "管理端不支持发放，玩家 17 的道具 1 余额仍为 %d。\n", after)
	return err
}

func itemBalance(s *life.Session, id int64) (uint64, error) {
	var balance uint64
	err := s.Call(func(c life.Context, _ *ownership.Window) error {
		if item := c.(core.Context).User().Storage().Items[id]; item != nil {
			balance = item.Amount()
		}
		return nil
	})
	return balance, err
}
