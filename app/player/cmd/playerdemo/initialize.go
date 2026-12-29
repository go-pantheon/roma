package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/go-pantheon/fabrica-net/xnet"
	dev "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	commands "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/storage"
	usercmd "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/user"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/service"
	heroobj "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

func visitPlayer(ctx context.Context, repo *memoryUserRepo, send life.SendFunc, run func(*core.Manager, *life.Session) error) error {
	mgr, _ := core.NewManager(slog.Default(), repo.node, domain.NewUserDomain(repo), nil)
	s, err := mgr.Connect(demoGateContext(ctx, "developer"), demoUID, core.NewResponser(send))
	if err == nil {
		err = run(mgr, s)
		s.Close()
	}
	return finishPlayer(ctx, mgr, err)
}

// Seed a pre-marker development save, including progress that initialization must preserve.
func existingPlayer(_ *core.Manager, s *life.Session) error {
	return s.Call(func(c life.Context, _ *ownership.Window) error {
		ctx := c.(core.Context)
		h, err := heroobj.NewHero(1)
		if err != nil {
			return err
		}
		h.Level, h.Skills[101], h.Equips = 2, 2, []int64{41}
		ctx.User().HeroList().Heroes[h.Id] = h
		prizes, err := gamedata.TryNewItemPrizes(map[int64]uint64{1: 7, 2: 100000001})
		if err != nil {
			return err
		}
		ctx.Changed()
		return storage.NewStorageDomain(slog.Default()).Add(ctx, storage.WithItems(prizes.Items()...))
	})
}

func runInitialization(ctx context.Context, out io.Writer, existing bool) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	if existing {
		if err := visitPlayer(ctx, repo, discardSend, existingPlayer); err != nil {
			return err
		}
	}
	x := initialization{out: out, existing: existing}
	var previous repoSnapshot
	for range 2 {
		x.reloaded = previous.exists
		err := visitPlayer(ctx, repo, x.send, x.run)
		if err != nil {
			return err
		}
		snap := repo.Snapshot()
		if previous.exists {
			if err := checkRelease(repo.node, previous, snap); err != nil {
				return err
			}
		}
		previous = snap
	}
	label := "新玩家已补齐角色和道具"
	if existing {
		label = "旧玩家保留等级、技能、装备及高余额"
	}
	_, err := fmt.Fprintln(out, label+"，消费后重新登录再执行，余额仍为 99999997。")
	return err
}

type initialization struct {
	out                io.Writer
	existing, reloaded bool
	logouts            int
}

func (x *initialization) send(m xnet.TunnelMessage) error {
	r, ok := m.(*intra.TunnelResponse)
	if ok && r.Mod == int32(mod.ModuleID_System) && r.Seq == int32(seq.SystemSeq_ServerLogout) {
		x.logouts++
		if x.existing {
			return errors.Join(discardSend(m), errors.New("模拟退出通知失败"))
		}
	}
	return discardSend(m)
}
func (x *initialization) run(mgr *core.Manager, s *life.Session) error {
	logger := slog.Default()
	uc := dev.NewDevUseCase(mgr, logger)
	inventory := storage.NewStorageDomain(logger)
	usercmd.NewAdminPlayerCommander(uc, inventory)
	commands.NewSubItemCommander(uc, inventory)
	svc := service.NewDevService(logger, uc, nil)
	err := s.Call(func(c life.Context, _ *ownership.Window) error {
		ctx := c.(core.Context)
		reply, err := svc.DevExecute(ctx, &msg.CSDevExecute{Mod: usercmd.Mod, Cmd: "Generate Admin Player"})
		if err != nil {
			return err
		}
		if reply == nil || reply.Code != msg.SCDevExecute_Succeeded || x.logouts != 1 {
			return fmt.Errorf("开发玩家初始化结果 %s，退出通知 %d 次", reply.GetCode(), x.logouts)
		}
		if x.existing && !x.reloaded {
			if !strings.Contains(reply.Message, "请重新登录核对") {
				return errors.New("退出通知失败后缺少重读提示")
			}
			if _, err = fmt.Fprintln(x.out, reply.Message); err != nil {
				return err
			}
		}
		return checkInitialization(ctx, x.existing, x.reloaded)
	})
	if err != nil || x.reloaded {
		return err
	}
	return s.Call(func(c life.Context, _ *ownership.Window) error {
		ctx := c.(core.Context)
		spend := inventoryStep{"Sub Item", "3", msg.SCDevExecute_Succeeded, 99999997, 0}
		return spend.execute(ctx, svc, io.Discard)
	})
}

func checkInitialization(ctx core.Context, existing, reloaded bool) error {
	u := ctx.User()
	heroes := u.HeroList().Heroes
	if len(heroes) != len(gamedata.GetHeroBaseDataList()) || heroes[1] == nil || heroes[2] == nil {
		return errors.New("角色未补齐")
	}
	h := heroes[1]
	if existing && (h.Level != 2 || h.Skills[101] != 2 || !slices.Equal(h.Equips, []int64{41})) {
		return errors.New("原有角色进度丢失")
	}
	want := map[int64]uint64{1: 100000000, 2: 100000000, 3: 100}
	if existing {
		want[2]++
	}
	if reloaded {
		want[1] -= 3
	}
	for id, n := range want {
		if it := u.Storage().Items[id]; it == nil || it.Amount() != n {
			return fmt.Errorf("初始化后道具 %d 余额应为 %d", id, n)
		}
	}
	return nil
}
