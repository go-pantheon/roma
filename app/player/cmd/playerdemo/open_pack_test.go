package main

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

var packGroupPattern = regexp.MustCompile(`开包命中第[ ]?[123][ ]?组`)

func TestInventoryIncludesOpenPack(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("open-pack-inventory"), false)
	var out bytes.Buffer
	require.NoError(t, runInventory(t.Context(), repo, &out))
	text := out.String()
	require.Contains(t, text, "容量不足未扣包")
	require.Regexp(t, packGroupPattern, text)
	require.Contains(t, text, "开包重载一致")
	require.Contains(t, text, "重载后道具 5 余额")
	require.Contains(t, text, "INVENTORY OK\n")
}

func TestOpenPackFlow(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	var out bytes.Buffer
	require.NoError(t, runOpenPack(t.Context(), &out))
	text := out.String()
	require.Contains(t, text, "容量不足未扣包")
	require.Regexp(t, packGroupPattern, text)
	require.Contains(t, text, "开包重载一致")
	require.Contains(t, text, "重载后道具 5 余额")
}

func TestOpenPackShardAutoUnlockAndReload(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("open-pack-unlock"), false)
	var out bytes.Buffer
	outcome, err := executeOpenPackDemo(t.Context(), repo, &out, demoShardNeed-1)
	require.NoError(t, err)
	require.True(t, outcome.unlockedHero2)
	require.Equal(t, map[int64]int64{1: 1, 2: 1}, outcome.wantHeroes)
	require.GreaterOrEqual(t, outcome.prizes[demoShardItemID], int64(1))
	require.Equal(t, (demoShardNeed-1)+uint64(outcome.prizes[demoShardItemID])-demoShardNeed, outcome.expectedItems[demoShardItemID])
	require.Contains(t, out.String(), "自动解锁角色 2")
	require.Contains(t, out.String(), "容量不足未扣包")
	require.Regexp(t, packGroupPattern, out.String())
	require.Contains(t, out.String(), "开包重载一致")
	snap := repo.Snapshot()
	require.Equal(t, 2, snap.acquires)
	require.Equal(t, 2, snap.releases)
	require.False(t, snap.held)
}

func TestOpenPackFullCapacityLeavesSaveUnchanged(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("open-pack-full"), false)
	item1Max := gamedata.GetResourceItemData(demoGuaranteedID).Max()
	item3Max := gamedata.GetResourceItemData(demoRecoveryID).Max()

	// 第一代：正式初始化并放满道具 1 + 1 个礼包 1。
	mgr1, storageDo1, _ := newOpenPackRuntime(repo, nil)
	err := func() error {
		s, err := mgr1.Connect(demoGateContext(t.Context(), "open-pack-full-seed"), demoUID, core.NewResponser(discardSend))
		if err != nil {
			return err
		}
		defer s.Close()
		return s.Call(func(c life.Context, _ *ownership.Window) error {
			return prepareFullPackState(c.(core.Context), storageDo1, item1Max, item3Max, 0)
		})
	}()
	require.NoError(t, finishPlayer(t.Context(), mgr1, err))
	seeded := repo.Snapshot()
	require.NoError(t, checkRelease(repo.node, repoSnapshot{}, seeded))

	// 第二代：仅在满额状态调用正式 UsePack，核对拒绝、不扣包、不标脏、不触发回调。
	var opened []int64
	mgr2, _, storageUC2 := newOpenPackRuntime(repo, func(groups []int64) {
		opened = append(opened, groups...)
	})
	var dirtyAfter bool
	err = func() error {
		s, err := mgr2.Connect(demoGateContext(t.Context(), "open-pack-full-check"), demoUID, core.NewResponser(discardSend))
		if err != nil {
			return err
		}
		defer s.Close()
		return s.Call(func(c life.Context, _ *ownership.Window) error {
			ctx := c.(core.Context)
			if err := verifyFullPackRejected(ctx, storageUC2, item1Max, &opened, io.Discard); err != nil {
				return err
			}
			dirtyAfter, _ = ctx.Changes()
			return nil
		})
	}()
	require.NoError(t, finishPlayer(t.Context(), mgr2, err))
	require.False(t, dirtyAfter)
	require.Empty(t, opened)

	// 第三代：只读重载确认礼包 1 与道具 1 均未被改动。
	mgr3, _, _ := newOpenPackRuntime(repo, nil)
	var afterItems, afterPacks map[int64]uint64
	err = mgr3.Execute(t.Context(), demoUID, core.NewResponser(discardSend), func(c life.Context) error {
		b := snapshotOpenPackBalances(c.(core.Context).User())
		afterItems, afterPacks = b.items, b.packs
		return checkHeroes(c.(core.Context).User(), map[int64]int64{1: 1})
	})
	require.NoError(t, finishPlayer(t.Context(), mgr3, err))
	require.Equal(t, uint64(1), afterPacks[demoPackID])
	require.Equal(t, item1Max, afterItems[demoGuaranteedID])
	require.GreaterOrEqual(t, afterItems[demoRecoveryID], uint64(10))
	require.LessOrEqual(t, afterItems[demoRecoveryID], item3Max)
}

func TestPackNotFoundEchoesID(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("absent"), false)
	mgr, _, uc := newOpenPackRuntime(repo, nil)
	session, err := connectDemo(mgr, t.Context(), "missing")
	require.NoError(t, err)
	err = session.Call(func(c life.Context, _ *ownership.Window) error {
		for _, id := range []int64{demoPackID, 99999} {
			reply, e := uc.UsePack(c.(core.Context), &msg.CSUsePack{Id: id})
			if e != nil {
				return e
			}
			if reply.GetId() != id || reply.GetCode() != msg.SCUsePack_ErrPackNotExist || len(reply.GetPrizes()) != 0 {
				return fmt.Errorf("missing pack %d: %v", id, reply)
			}
		}
		return nil
	})
	session.Close()
	require.NoError(t, finishPlayer(t.Context(), mgr, err))
}
