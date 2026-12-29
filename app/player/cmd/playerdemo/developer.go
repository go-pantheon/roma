package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/go-pantheon/fabrica-util/xtime"
	dev "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	commands "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/storage"
	system "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/system"
	usercmd "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/user"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/service"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type developerStep func(core.Context, msg.DevServiceServer) error

func runDeveloper(ctx context.Context, out io.Writer) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	for _, step := range []developerStep{stock, clearStock, advanceAndCharge, resetOffset, checkReset} {
		err := visitPlayer(ctx, repo, discardSend, func(mgr *core.Manager, s *life.Session) error {
			logger := slog.Default()
			uc := dev.NewDevUseCase(mgr, logger)
			items := storage.NewStorageDomain(logger)
			commands.NewAddItemCommander(uc, items)
			commands.NewAddPackCommander(uc, items)
			commands.NewClearCommander(uc, items)
			system.NewChangeTimeCommander(uc)
			system.NewShowTimeCommander(uc)
			usercmd.NewSimulateRechargeCommander(uc)
			svc := service.NewDevService(logger, uc, nil)
			return s.Call(func(c life.Context, _ *ownership.Window) error { return step(c.(core.Context), svc) })
		})
		if err != nil {
			return err
		}
	}
	snap := repo.Snapshot()
	if snap.held || snap.releases != 5 || snap.acquires != 5 || !repo.node.Valid() {
		return errors.New("开发命令写权交接异常")
	}
	_, err := fmt.Fprintln(out, "单独清空后重载，库存为空。调时 30 分钟、模拟充值 99 分，重载为 0.99。非法值已拒绝，偏移已重置。")
	return err
}

func stock(c core.Context, svc msg.DevServiceServer) error {
	for _, step := range []inventoryStep{{"Add Item", "7", msg.SCDevExecute_Succeeded, 7, 0}, {"Add Pack", "6", msg.SCDevExecute_Succeeded, 7, 6}} {
		if err := step.execute(c, svc, io.Discard); err != nil {
			return err
		}
	}
	return nil
}

func clearStock(c core.Context, svc msg.DevServiceServer) error {
	b := c.User().Storage().EncodeClient()
	if b.Items[1] != 7 || b.Packs[1] != 6 {
		return errors.New("清空前余额异常")
	}
	return command(c, svc, commands.Mod, "Clear", nil, msg.SCDevExecute_Succeeded)
}

func command(c core.Context, svc msg.DevServiceServer, mod, name string, args map[string]string, code msg.SCDevExecute_Code) error {
	reply, err := svc.DevExecute(c, &msg.CSDevExecute{Mod: mod, Cmd: name, Args: args})
	if err != nil {
		return err
	}
	if reply == nil || reply.Code != code || (code != msg.SCDevExecute_Succeeded && reply.Message == "") {
		return fmt.Errorf("%s 执行结果异常 %v", name, reply)
	}
	return nil
}

func advanceAndCharge(c core.Context, svc msg.DevServiceServer) error {
	inv := c.User().Storage()
	if len(inv.Items)+len(inv.Packs)+len(inv.RecoveryInfos) != 0 {
		return errors.New("单独清空后重载仍有库存")
	}
	if err := command(c, svc, system.Mod, "Change time", map[string]string{"Minutes": "30"}, msg.SCDevExecute_Succeeded); err != nil {
		return err
	}
	before := xtime.Format(c.User().Now())
	show, err := svc.DevExecute(c, &msg.CSDevExecute{Mod: system.Mod, Cmd: "Show current time"})
	if err != nil {
		return err
	}
	if show == nil || show.Code != msg.SCDevExecute_Succeeded || (show.Message != before && show.Message != xtime.Format(c.User().Now())) {
		return errors.New("当前时间与玩家时间不一致")
	}
	return command(c, svc, usercmd.Mod, "Simulate Recharge", map[string]string{"Cents": "99"}, msg.SCDevExecute_Succeeded)
}

func resetOffset(c core.Context, svc msg.DevServiceServer) error {
	if err := checkDeveloper(c, 30*time.Minute); err != nil {
		return err
	}
	for _, n := range []string{"-1", "x", "9223372036854775808"} {
		if err := command(c, svc, system.Mod, "Change time", map[string]string{"Minutes": n}, msg.SCDevExecute_ErrArgFormat); err != nil {
			return err
		}
		if err := command(c, svc, usercmd.Mod, "Simulate Recharge", map[string]string{"Cents": n}, msg.SCDevExecute_ErrArgFormat); err != nil {
			return err
		}
	}
	if err := checkDeveloper(c, 30*time.Minute); err != nil {
		return err
	}
	return command(c, svc, system.Mod, "Change time", map[string]string{"Minutes": "0"}, msg.SCDevExecute_Succeeded)
}

func checkReset(c core.Context, _ msg.DevServiceServer) error { return checkDeveloper(c, 0) }

func checkDeveloper(c core.Context, offset time.Duration) error {
	u := c.User()
	if u.Dev().TimeOffset() != offset || u.Recharge().EncodeClient() != 0.99 {
		return fmt.Errorf("偏移 %s，模拟充值 %.2f", u.Dev().TimeOffset(), u.Recharge().EncodeClient())
	}
	return nil
}
