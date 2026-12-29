package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/gen/app/player/handler"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/protobuf/proto"
)

// 只在同一玩家的事件队列中记录和检查，停机后再核对最终结果。
type unlockTrace struct {
	upgradeEvents, upgradePushes []map[int64]uint64
	events                       []uint64
	balances                     []uint64
	heroes                       []int64
	err                          error
}

func (t *unlockTrace) onItems(_ core.Context, arg *life.EventArg) error {
	ids := life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)
	amounts := life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)
	if len(ids) == 0 || len(ids) != len(amounts) {
		t.err = errors.New("材料更新事件缺少余额快照")
		return t.err
	}
	if slices.Equal(ids, []int64{5}) {
		t.events = append(t.events, amounts[0])
		return nil
	}
	event := make(map[int64]uint64, len(ids))
	for i, id := range ids {
		event[id] = amounts[i]
	}
	t.upgradeEvents = append(t.upgradeEvents, event)
	return nil
}

func (t *unlockTrace) checkUpgrade(upgraded bool) error {
	var want []map[int64]uint64
	if upgraded {
		want = []map[int64]uint64{{3: 20}, {4: 2}, {3: 0, 4: 0}}
	}
	if !slices.EqualFunc(t.upgradeEvents, want, maps.Equal) || !slices.EqualFunc(t.upgradePushes, want, maps.Equal) {
		return fmt.Errorf("升级材料事件 %v 或通知 %v 与预期不符", t.upgradeEvents, t.upgradePushes)
	}
	return t.err
}

func (t *unlockTrace) receive(out xnet.TunnelMessage) error {
	r := out.(*intra.TunnelResponse)
	defer handler.PutPlayerTunnelResponse(r)
	if t.err == nil {
		t.err = t.record(r)
	}
	return t.err
}

func (t *unlockTrace) record(r *intra.TunnelResponse) error {
	if r.Obj != demoUID {
		return fmt.Errorf("通知发给了错误的玩家 %d", r.Obj)
	}
	switch {
	case r.Mod == int32(mod.ModuleID_Storage) && r.Seq == int32(seq.StorageSeq_PushItemUpdated):
		var update msg.SCPushItemUpdated
		if err := proto.Unmarshal(r.Data, &update); err != nil {
			return err
		}
		amount, ok := update.Items[5]
		if !ok && len(update.Packs) == 0 {
			t.upgradePushes = append(t.upgradePushes, update.Items)
			return nil
		}
		if len(update.Items) != 1 || len(update.Packs) != 0 {
			return errors.New("材料通知内容异常")
		}
		t.balances = append(t.balances, amount)
	case r.Mod == int32(mod.ModuleID_Hero) && r.Seq == int32(seq.HeroSeq_PushHeroUnlock):
		var unlock msg.SCPushHeroUnlock
		if err := proto.Unmarshal(r.Data, &unlock); err != nil {
			return err
		}
		if len(unlock.Heroes) != 1 || !slices.Equal(t.balances, []uint64{5, 6, 0}) {
			return errors.New("扣料完成前收到解锁通知")
		}
		for _, h := range unlock.Heroes {
			t.heroes = append(t.heroes, h.GetId())
		}
	default:
		return fmt.Errorf("未预期的通知 %d/%d", r.Mod, r.Seq)
	}
	return nil
}

func (t *unlockTrace) check(balances []uint64, heroes []int64) error {
	if t.err != nil {
		return t.err
	}
	if !slices.Equal(t.events, balances) || !slices.Equal(t.balances, balances) || !slices.Equal(t.heroes, heroes) {
		return fmt.Errorf("材料事件 %v、余额通知 %v 或解锁通知 %v 与预期不符", t.events, t.balances, t.heroes)
	}
	return nil
}
