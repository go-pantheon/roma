package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/go-pantheon/fabrica-kit/profile"
	herobiz "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/biz"
	hero "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

func inventoryDemo(ctx context.Context, out io.Writer, mode string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	initProfile()
	if err := loadCatalog(filepath.Join(filepath.Dir(exe), "catalog")); err != nil {
		return err
	}
	switch mode {
	case "--inventory":
		return runInventory(ctx, newMemoryUserRepo(newLocalNode(rand.Text()), false), out)
	case "--admin":
		return runAdmin(ctx, out)
	case "--player-idle":
		return runIdleReconnect(ctx, out)
	case "--check-progression":
		return runCheckProgression(out)
	case "--delivery":
		return runDeliveryDemo(ctx, out)
	}
	return runUnlock(ctx, newMemoryUserRepo(newLocalNode(rand.Text()), false), out)
}

func loadCatalog(dir string) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("加载游戏数据 %s 失败：%v", dir, cause)
		}
	}()
	gamedata.Load(dir)
	return nil
}

func runUnlock(ctx context.Context, repo *memoryUserRepo, out io.Writer) error {
	first, err := unlockGeneration(ctx, repo, repoSnapshot{}, out)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "玩家 17 的进程内存档已保存至版本 %d，写权已释放。\n", first.version); err != nil {
		return err
	}
	if _, err := unlockGeneration(ctx, repo, first, out); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "重新加载版本 %d，角色 1 为 2 级，角色 2 为 1 级，材料余额为 0，未重复扣料、授予或保存。\nUNLOCKED 17 2\n", first.version)
	return err
}

func unlockGeneration(ctx context.Context, repo *memoryUserRepo, previous repoSnapshot, out io.Writer) (repoSnapshot, error) {
	log := slog.Default()
	mgr, _ := core.NewManager(log, repo.node, domain.NewUserDomain(repo))
	items := storage.NewStorageDomain(log)
	var trace unlockTrace
	mgr.RegisterEvent(core.EventStorageItemUpdated, trace.onItems)
	heroes := herobiz.NewHeroUseCase(mgr, log, hero.NewHeroDomain(log), items)

	var err error
	if !previous.exists {
		err = earnHero(ctx, mgr, heroes, items, &trace, out)
	} else {
		// 无开发者身份的离线 Execute 只允许加载现有玩家。
		err = mgr.Execute(ctx, demoUID, core.NewResponser(trace.receive), func(c life.Context) error {
			u := c.(core.Context).User()
			if u.Version != previous.version || u.ServerVersion != profile.Version() {
				return fmt.Errorf("重载版本不符：%d，%s", u.Version, u.ServerVersion)
			}
			return checkUpgraded(u)
		})
	}
	if err := finishPlayer(ctx, mgr, err); err != nil {
		return repoSnapshot{}, err
	}
	snap := repo.Snapshot()
	if err := checkRelease(repo.node, previous, snap); err != nil {
		return repoSnapshot{}, err
	}
	if previous.exists {
		return snap, errors.Join(trace.check(nil, nil), trace.checkUpgrade(false))
	}
	return snap, errors.Join(trace.check([]uint64{5, 6, 0}, []int64{2}), trace.checkUpgrade(true))
}

func checkRelease(node ownership.Node, prev, snap repoSnapshot) error {
	n := prev.acquires + 1
	t := snap.lastToken
	if !node.Valid() || !snap.exists || snap.held || snap.acquires != n || snap.releases != n ||
		t != snap.releaseToken || t.Epoch != int64(n) || t.BootID != node.BootID() ||
		t.ActivationID == "" || t.ActivationID == prev.lastToken.ActivationID {
		return fmt.Errorf("第 %d 次激活的写权获取或释放记录异常", n)
	}
	if snap.saves == 0 || snap.version != int64(snap.saves) ||
		(prev.exists && (snap.version != prev.version || snap.saves != prev.saves)) {
		return fmt.Errorf("第 %d 次激活后版本或保存次数异常：%d，%d", n, snap.version, snap.saves)
	}
	return nil
}

func earnHero(ctx context.Context, mgr *core.Manager, heroes *herobiz.HeroUseCase, items *storage.StorageDomain, trace *unlockTrace, out io.Writer) error {
	s, err := mgr.Connect(demoGateContext(ctx, "unlock"), demoUID, core.NewResponser(trace.receive))
	if err != nil {
		return err
	}
	defer s.Close()
	add := func(amount uint64) error {
		prize, err := gamedata.TryNewItemPrize(5, amount)
		if err != nil {
			return err
		}
		return s.Call(func(c life.Context, _ *ownership.Window) error {
			if err := items.Add(c.(core.Context), storage.WithItems(prize)); err != nil {
				return err
			}
			if amount == 1 {
				return checkUnlocked(c.(core.Context).User())
			}
			return nil
		})
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		if err := checkHeroes(u, map[int64]int64{1: 1}); err != nil {
			return err
		}
		if u.Storage().Items[5] != nil {
			return errors.New("新玩家已有材料 5")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := add(5); err != nil {
		return err
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		if item := u.Storage().Items[5]; item == nil || item.Amount() != 5 {
			return errors.New("材料不足时余额应为 5")
		}
		return errors.Join(checkHeroes(u, map[int64]int64{1: 1}), trace.check([]uint64{5}, nil))
	}); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "玩家 17 初始拥有角色 1。获得 5 份材料（道具 5），还差 1 份才能解锁角色 2。"); err != nil {
		return err
	}
	if err := add(1); err != nil {
		return err
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		return errors.Join(checkUnlocked(c.(core.Context).User()), trace.check([]uint64{5, 6, 0}, []int64{2}))
	}); err != nil {
		return err
	}
	if _, err = fmt.Fprintln(out, "再获得 1 份材料，凑齐并消耗 6 份，余额变为 0。收到一次角色 2 解锁通知。"); err != nil {
		return err
	}
	if err := s.Call(func(c life.Context, _ *ownership.Window) error {
		return upgrade(c.(core.Context), heroes, items)
	}); err != nil {
		return err
	}
	if err := s.Call(func(life.Context, *ownership.Window) error { return trace.checkUpgrade(true) }); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "缺少道具 4 时升级失败，未扣料。补齐后消耗道具 3 × 20 和道具 4 × 2，角色 1 升到 2 级。")
	return err
}

func checkHeroes(u *userobj.User, levels map[int64]int64) error {
	heroes := u.HeroList().Heroes
	if u.ID != demoUID || len(heroes) != len(levels) {
		return fmt.Errorf("玩家 %d 的角色列表应为 %v", u.ID, levels)
	}
	for id, want := range levels {
		if h := heroes[id]; h == nil || h.Id != id || h.Level != want {
			return fmt.Errorf("角色 %d 缺失或等级不符", id)
		}
	}
	return nil
}

func checkUnlocked(u *userobj.User) error {
	if item := u.Storage().Items[5]; item == nil || item.Amount() != 0 {
		return errors.New("材料 5 的零余额记录缺失或数值不符")
	}
	return checkHeroes(u, map[int64]int64{1: 1, 2: 1})
}

func upgrade(ctx core.Context, heroes *herobiz.HeroUseCase, items *storage.StorageDomain) error {
	add := func(id int64, n uint64) error {
		prize, err := gamedata.TryNewItemPrize(id, n)
		if err != nil {
			return err
		}
		return items.Add(ctx, storage.WithItems(prize))
	}
	if err := add(3, 20); err != nil {
		return err
	}
	req := &msg.CSHeroLevelUpgrade{HeroId: 1}
	res, err := heroes.HeroLevelUpgrade(ctx, req)
	if err != nil {
		return err
	}
	u := ctx.User()
	if res == nil || res.Code != msg.SCHeroLevelUpgrade_ErrCostNotEnough || res.Hero != nil ||
		u.Storage().Items[3] == nil || u.Storage().Items[3].Amount() != 20 || u.Storage().Items[4] != nil {
		return errors.New("材料不足时升级结果或余额异常")
	}
	if err := checkUnlocked(u); err != nil {
		return err
	}
	if err := add(4, 2); err != nil {
		return err
	}
	res, err = heroes.HeroLevelUpgrade(ctx, req)
	if err != nil {
		return err
	}
	if res == nil || res.Code != msg.SCHeroLevelUpgrade_Succeeded || res.Hero.GetId() != 1 || res.Hero.GetLevel() != 2 {
		return errors.New("材料齐备后升级应返回角色 1 的新等级")
	}
	return checkUpgraded(u)
}

func checkUpgraded(u *userobj.User) error {
	for _, id := range []int64{3, 4, 5} {
		if item := u.Storage().Items[id]; item == nil || item.Amount() != 0 {
			return fmt.Errorf("材料 %d 的零余额记录缺失或数值不符", id)
		}
	}
	return checkHeroes(u, map[int64]int64{1: 2, 2: 1})
}
