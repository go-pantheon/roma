package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	dev "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	commands "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/storage"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/service"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

func runInventory(ctx context.Context, repo *memoryUserRepo, out io.Writer) error {
	if err := runRecovery(ctx, out); err != nil {
		return err
	}
	if err := loginRecovery(ctx, out); err != nil {
		return err
	}
	for _, existing := range []bool{false, true} {
		if err := runInitialization(ctx, out, existing); err != nil {
			return err
		}
	}
	if err := runDeveloper(ctx, out); err != nil {
		return err
	}
	if err := runPrizes(ctx, out); err != nil {
		return err
	}
	if err := runOpenPack(ctx, out); err != nil {
		return err
	}
	var prev repoSnapshot
	var restored *msg.UserStorageProto
	for range 2 {
		mgr, _ := core.NewManager(slog.Default(), repo.node, domain.NewUserDomain(repo), nil)
		var err error
		if !prev.exists {
			err = editInventory(ctx, mgr, out)
		} else {
			err = mgr.Execute(ctx, demoUID, core.NewResponser(discardSend), func(c life.Context) error {
				user := c.(core.Context).User()
				restored = user.Storage().EncodeClient()
				if user.Version != prev.version || restored.Items[1] != 4 || restored.Packs[1] != 97 {
					return errors.New("库存重载后的余额或版本不符")
				}
				return nil
			})
		}
		if err = finishPlayer(ctx, mgr, err); err != nil {
			return err
		}
		snap := repo.Snapshot()
		if err = checkRelease(repo.node, prev, snap); err != nil {
			return err
		}
		if prev.exists && snap.version != prev.version {
			return errors.New("仅重载时出现额外写入")
		}
		prev = snap
	}
	_, err := fmt.Fprintf(out, "重载版本 %d，玩家 17 的道具 1 余额为 %d，礼包 1 余额为 %d。\nINVENTORY OK\n", prev.version, restored.Items[1], restored.Packs[1])
	return err
}

type inventoryStep struct {
	command, amount string
	code            msg.SCDevExecute_Code
	items, packs    uint64
}

func editInventory(ctx context.Context, mgr *core.Manager, out io.Writer) error {
	log := slog.Default()
	uc := dev.NewDevUseCase(mgr, log)
	domain := storage.NewStorageDomain(log)
	commands.NewAddItemCommander(uc, domain)
	commands.NewAddPackCommander(uc, domain)
	commands.NewSubItemCommander(uc, domain)
	commands.NewSubPackCommander(uc, domain)
	svc := service.NewDevService(log, uc, nil)
	session, err := mgr.Connect(demoGateContext(ctx, "inventory"), demoUID, core.NewResponser(discardSend))
	if err != nil {
		return err
	}
	defer session.Close()
	for _, step := range []inventoryStep{
		{"Add Item", "7", msg.SCDevExecute_Succeeded, 7, 0},
		{"Add Pack", "101", msg.SCDevExecute_Succeeded, 7, 100},
		{"Add Pack", "1", msg.SCDevExecute_Succeeded, 7, 100},
		{"Sub Pack", "100", msg.SCDevExecute_Succeeded, 7, 0},
		{"Sub Pack", "1", msg.SCDevExecute_ErrUnspecified, 7, 0},
		{"Add Pack", "99", msg.SCDevExecute_Succeeded, 7, 99},
		{"Add Pack", "2", msg.SCDevExecute_Succeeded, 7, 100},
		{"Sub Pack", "3", msg.SCDevExecute_Succeeded, 7, 97},
		{"Sub Item", "8", msg.SCDevExecute_ErrUnspecified, 7, 97},
		{"Sub Item", "0", msg.SCDevExecute_ErrArgFormat, 7, 97},
		{"Sub Item", "3", msg.SCDevExecute_Succeeded, 4, 97},
	} {
		if err = session.Call(func(c life.Context, _ *ownership.Window) error {
			return step.execute(c.(core.Context), svc, out)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (step inventoryStep) execute(c core.Context, svc msg.DevServiceServer, out io.Writer) error {
	reply, err := svc.DevExecute(c, &msg.CSDevExecute{Mod: commands.Mod, Cmd: step.command, Args: map[string]string{"ItemID": "1", "Amount": step.amount}})
	if err != nil {
		return err
	}
	if reply == nil || reply.Code != step.code || (step.code != msg.SCDevExecute_Succeeded && reply.Message == "") {
		return fmt.Errorf("%s %s 返回结果不符，期望 %s，实际 %s", step.command, step.amount, step.code, reply.GetCode())
	}
	balances := c.User().Storage().EncodeClient()
	items, packs := balances.Items[1], balances.Packs[1]
	_, hasPack := balances.Packs[1]
	if items != step.items || packs != step.packs || hasPack != (step.packs != 0) {
		return fmt.Errorf("%s %s 后余额不符，道具 %d，礼包 %d", step.command, step.amount, items, packs)
	}
	result := "成功"
	if step.code != msg.SCDevExecute_Succeeded {
		result = "拒绝"
	}
	_, err = fmt.Fprintf(out, "%s %s · %s · 道具 %d，礼包 %d\n", step.command, step.amount, result, items, packs)
	return err
}
