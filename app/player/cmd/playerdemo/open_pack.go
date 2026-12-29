package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"

	herobiz "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/biz"
	hero "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	storagebiz "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	userdom "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	demoPackID       = int64(1)
	demoGuaranteedID = int64(1)
	demoShardItemID  = int64(5)
	demoUnlockHeroID = int64(2)
	demoRecoveryID   = int64(3)
	demoShardNeed    = uint64(6)
)

type openPackBalances struct {
	items map[int64]uint64
	packs map[int64]uint64
}

type openPackOutcome struct {
	group         int64
	prizes        map[int64]int64
	expectedItems map[int64]uint64
	wantHeroes    map[int64]int64
	unlockedHero2 bool
}

func runOpenPack(ctx context.Context, out io.Writer) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	_, err := executeOpenPackDemo(ctx, repo, out, 0)
	return err
}

func newOpenPackRuntime(repo *memoryUserRepo, observe func([]int64)) (*core.Manager, *storage.StorageDomain, *storagebiz.StorageUseCase) {
	log := slog.Default()
	mgr, _ := core.NewManager(log, repo.node, userdom.NewUserDomain(repo), nil)
	storageDo := storage.NewStorageDomain(log)
	if observe != nil {
		storageDo.OnPackOpened(observe)
	}
	herobiz.NewHeroUseCase(mgr, log, hero.NewHeroDomain(log), storageDo)
	storageUC := storagebiz.NewStorageUseCase(mgr, log, storageDo, nil)
	return mgr, storageDo, storageUC
}

func snapshotOpenPackBalances(u *userobj.User) openPackBalances {
	st := u.Storage().EncodeClient()
	return openPackBalances{
		items: maps.Clone(st.Items),
		packs: maps.Clone(st.Packs),
	}
}

func executeOpenPackDemo(ctx context.Context, repo *memoryUserRepo, out io.Writer, seedShards uint64) (openPackOutcome, error) {
	packData := gamedata.GetResourcePackData(demoPackID)
	item1 := gamedata.GetResourceItemData(demoGuaranteedID)
	item3 := gamedata.GetResourceItemData(demoRecoveryID)
	if packData == nil || item1 == nil || item3 == nil {
		return openPackOutcome{}, errors.New("缺少开包所需的物品或礼包配置")
	}

	var openedGroups []int64
	mgr, storageDo, storageUC := newOpenPackRuntime(repo, func(groups []int64) {
		openedGroups = append(openedGroups, groups...)
	})

	var outcome openPackOutcome
	err := func() error {
		session, err := mgr.Connect(demoGateContext(ctx, "open-pack"), demoUID, core.NewResponser(discardSend))
		if err != nil {
			return err
		}
		defer session.Close()

		// 1. 核对正式初始化，并放满必得道具 1 与 1 个礼包 1。
		if err := session.Call(func(c life.Context, _ *ownership.Window) error {
			return prepareFullPackState(c.(core.Context), storageDo, item1.Max(), item3.Max(), seedShards)
		}); err != nil {
			return err
		}

		// 2. 满额时调用正式 StorageUseCase.UsePack，应拒绝、不扣包、不标脏、不触发回调。
		if err := session.Call(func(c life.Context, _ *ownership.Window) error {
			return verifyFullPackRejected(c.(core.Context), storageUC, item1.Max(), &openedGroups, out)
		}); err != nil {
			return err
		}

		// 3. 腾出道具 1 容量。
		if err := session.Call(func(c life.Context, _ *ownership.Window) error {
			costs, err := gamedata.TryNewCosts(map[int64]uint64{demoGuaranteedID: item1.Max()})
			if err != nil {
				return err
			}
			return storageDo.Cost(c.(core.Context), costs)
		}); err != nil {
			return err
		}

		// 4. 正常打开 1 个礼包，分别核对组号、回包奖品、碎片解锁与库存余额。
		return session.Call(func(c life.Context, _ *ownership.Window) error {
			var openErr error
			outcome, openErr = openSinglePack(c.(core.Context), storageUC, packData, &openedGroups)
			return openErr
		})
	}()
	if err = finishPlayer(ctx, mgr, err); err != nil {
		return openPackOutcome{}, err
	}
	first := repo.Snapshot()
	if err := checkRelease(repo.node, repoSnapshot{}, first); err != nil {
		return openPackOutcome{}, err
	}

	// 5. 独立管理器重载读回，核对无额外写入、英雄与库存一致。
	var reloadOpened int
	reloadMgr, _, _ := newOpenPackRuntime(repo, func([]int64) { reloadOpened++ })
	reloadErr := reloadMgr.Execute(ctx, demoUID, core.NewResponser(discardSend), func(c life.Context) error {
		return verifyOpenPackReload(c.(core.Context).User(), first.version, outcome)
	})
	if err := finishPlayer(ctx, reloadMgr, reloadErr); err != nil {
		return openPackOutcome{}, err
	}
	second := repo.Snapshot()
	if err := checkRelease(repo.node, first, second); err != nil {
		return openPackOutcome{}, err
	}
	if reloadOpened != 0 {
		return openPackOutcome{}, fmt.Errorf("重载阶段意外触发开包回调 %d 次", reloadOpened)
	}

	unlockNote := "未达 6 份碎片，保持角色 1"
	if outcome.unlockedHero2 {
		unlockNote = "碎片达 6 份自动解锁角色 2 并扣 6"
	}
	if _, err := fmt.Fprintf(out, "开包命中第 %d 组 · 回包奖品：%s · %s · 重载后道具 5 余额 %d · 重载版本 %d，开包重载一致。\n",
		outcome.group+1, formatPackPrizes(outcome.prizes), unlockNote, outcome.expectedItems[demoShardItemID], second.version); err != nil {
		return openPackOutcome{}, err
	}
	return outcome, nil
}

func prepareFullPackState(ctx core.Context, storageDo *storage.StorageDomain, item1Max, item3Max, seedShards uint64) error {
	u := ctx.User()
	if err := checkHeroes(u, map[int64]int64{1: 1}); err != nil {
		return err
	}
	initBal := snapshotOpenPackBalances(u)
	if initBal.items[2] != 100 || initBal.items[demoRecoveryID] < 10 || initBal.items[demoRecoveryID] > item3Max ||
		initBal.items[demoGuaranteedID] != 0 || initBal.items[demoShardItemID] != 0 {
		return fmt.Errorf("正式初始化库存异常：%v", initBal.items)
	}
	toAdd := map[int64]uint64{demoGuaranteedID: item1Max}
	if seedShards > 0 {
		toAdd[demoShardItemID] = seedShards
	}
	itemPrizes, err := gamedata.TryNewItemPrizes(toAdd)
	if err != nil {
		return err
	}
	packPrize, err := gamedata.TryNewPackPrize(demoPackID, 1)
	if err != nil {
		return err
	}
	return storageDo.Add(ctx, storage.WithItems(itemPrizes.Items()...), storage.WithPacks(packPrize))
}

func verifyFullPackRejected(ctx core.Context, storageUC *storagebiz.StorageUseCase, item1Max uint64, openedGroups *[]int64, out io.Writer) error {
	before := snapshotOpenPackBalances(ctx.User())
	if before.packs[demoPackID] != 1 || before.items[demoGuaranteedID] != item1Max {
		return fmt.Errorf("满额准备状态异常：道具 1=%d，礼包 1=%d", before.items[demoGuaranteedID], before.packs[demoPackID])
	}
	reply, err := storageUC.UsePack(ctx, &msg.CSUsePack{Id: demoPackID})
	if err != nil {
		return err
	}
	if reply == nil || reply.Id != demoPackID || reply.Code != msg.SCUsePack_ErrPackLimit || len(reply.Prizes) != 0 {
		return fmt.Errorf("满额开包应被拒绝，实际返回 id=%d code=%v prizes=%v", reply.GetId(), reply.GetCode(), reply.GetPrizes())
	}
	if dirty, _ := ctx.Changes(); dirty {
		return errors.New("满额开包失败后不应标记脏状态")
	}
	if len(*openedGroups) != 0 {
		return fmt.Errorf("满额开包失败后不应触发回调，实际 %v", *openedGroups)
	}
	after := snapshotOpenPackBalances(ctx.User())
	if !maps.Equal(after.packs, before.packs) || !maps.Equal(after.items, before.items) {
		return fmt.Errorf("满额开包失败后库存发生变化：before=%+v after=%+v", before, after)
	}
	if err := checkHeroes(ctx.User(), map[int64]int64{1: 1}); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "必得道具 1 已满额，开包拒绝，容量不足未扣包（礼包 1 仍为 1）。")
	return err
}

func openSinglePack(ctx core.Context, storageUC *storagebiz.StorageUseCase, packData *gamedata.ResourcePackData, openedGroups *[]int64) (openPackOutcome, error) {
	before := snapshotOpenPackBalances(ctx.User())
	if before.packs[demoPackID] != 1 || before.items[demoGuaranteedID] != 0 {
		return openPackOutcome{}, fmt.Errorf("开包前余额异常：道具 1=%d，礼包 1=%d", before.items[demoGuaranteedID], before.packs[demoPackID])
	}
	reply, err := storageUC.UsePack(ctx, &msg.CSUsePack{Id: demoPackID})
	if err != nil {
		return openPackOutcome{}, err
	}
	if reply == nil || reply.Id != demoPackID || reply.Code != msg.SCUsePack_Succeeded || len(reply.Prizes) == 0 {
		return openPackOutcome{}, fmt.Errorf("正常开包失败：code=%v prizes=%v", reply.GetCode(), reply.GetPrizes())
	}
	if len(*openedGroups) != 1 {
		return openPackOutcome{}, fmt.Errorf("开包回调组号数量异常：%v", *openedGroups)
	}
	group := (*openedGroups)[0]
	if group < 0 || int(group) >= len(packData.GroupWeight) {
		return openPackOutcome{}, fmt.Errorf("开包命中组号越界：%d", group)
	}
	if err := checkPackPrizesBounds(packData, group, reply.Prizes); err != nil {
		return openPackOutcome{}, err
	}

	totalShards := before.items[demoShardItemID] + uint64(reply.Prizes[demoShardItemID])
	unlockedHero2 := totalShards >= demoShardNeed
	wantHeroes := map[int64]int64{1: 1}
	if unlockedHero2 {
		wantHeroes[demoUnlockHeroID] = 1
	}
	if err := checkHeroes(ctx.User(), wantHeroes); err != nil {
		return openPackOutcome{}, err
	}

	expectedItems := maps.Clone(before.items)
	for id, amount := range reply.Prizes {
		expectedItems[id] += uint64(amount)
	}
	if unlockedHero2 {
		expectedItems[demoShardItemID] -= demoShardNeed
	}

	after := snapshotOpenPackBalances(ctx.User())
	if len(after.packs) != 0 {
		return openPackOutcome{}, fmt.Errorf("开包后礼包未扣空：%v", after.packs)
	}
	if err := checkExactItemBalances(after.items, expectedItems); err != nil {
		return openPackOutcome{}, err
	}

	return openPackOutcome{
		group:         group,
		prizes:        maps.Clone(reply.Prizes),
		expectedItems: expectedItems,
		wantHeroes:    wantHeroes,
		unlockedHero2: unlockedHero2,
	}, nil
}

func checkPackPrizesBounds(packData *gamedata.ResourcePackData, group int64, prizes map[int64]int64) error {
	for id, amt := range prizes {
		if gamedata.GetResourceItemData(id) == nil || amt <= 0 {
			return fmt.Errorf("回包包含非法奖品：id=%d amount=%d", id, amt)
		}
	}
	lower := make(map[int64]uint64)
	if packData.ItemsItemPrizes != nil {
		for _, p := range packData.ItemsItemPrizes.Items() {
			lower[p.Data().Id()] += p.Amount()
		}
	}
	if int(group) < len(packData.GroupItemsItemPrizesList) && packData.GroupItemsItemPrizesList[group] != nil {
		for _, p := range packData.GroupItemsItemPrizesList[group].Items() {
			lower[p.Data().Id()] += p.Amount()
		}
	}
	for id, minAmt := range lower {
		if uint64(prizes[id]) < minAmt {
			return fmt.Errorf("命中第 %d 组时回包道具 %d 数量 %d 低于固定下限 %d", group+1, id, prizes[id], minAmt)
		}
	}
	return nil
}

func checkExactItemBalances(got, want map[int64]uint64) error {
	for id, wantAmt := range want {
		if got[id] != wantAmt {
			return fmt.Errorf("道具 %d 余额应为 %d，实际 %d", id, wantAmt, got[id])
		}
	}
	for id, gotAmt := range got {
		if _, ok := want[id]; !ok && gotAmt != 0 {
			return fmt.Errorf("出现预期外道具 %d=%d", id, gotAmt)
		}
	}
	return nil
}

func verifyOpenPackReload(u *userobj.User, wantVersion int64, outcome openPackOutcome) error {
	if u.Version != wantVersion {
		return fmt.Errorf("开包重载版本不符：want=%d got=%d", wantVersion, u.Version)
	}
	if err := checkHeroes(u, outcome.wantHeroes); err != nil {
		return err
	}
	got := snapshotOpenPackBalances(u)
	if len(got.packs) != 0 {
		return fmt.Errorf("开包重载后礼包余额异常：%v", got.packs)
	}
	checked := make(map[int64]bool, len(outcome.expectedItems)+len(got.items))
	for id := range outcome.expectedItems {
		checked[id] = true
	}
	for id := range got.items {
		checked[id] = true
	}
	for id := range checked {
		wantAmt := outcome.expectedItems[id]
		gotAmt := got.items[id]
		d := gamedata.GetResourceItemData(id)
		if d != nil && d.Type == gamedata.ItemTypeRecovery {
			if gotAmt < wantAmt || gotAmt > d.Max() {
				return fmt.Errorf("恢复类道具 %d 重载余额 %d 超出范围 [%d, %d]", id, gotAmt, wantAmt, d.Max())
			}
			continue
		}
		if gotAmt != wantAmt {
			return fmt.Errorf("重载后道具 %d 余额应为 %d，实际 %d", id, wantAmt, gotAmt)
		}
	}
	return nil
}

func formatPackPrizes(prizes map[int64]int64) string {
	ids := slices.Sorted(maps.Keys(prizes))
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("道具%d×%d", id, prizes[id]))
	}
	return strings.Join(parts, "、")
}
