package biz

import (
	"testing"
	"time"

	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// Sample the live player at the instant each notification leaves the use case.
type heroNoticeContext struct {
	core.Context
	observe func(proto.Message)
}

func (c heroNoticeContext) Push(mod, seq int32, obj int64, msg proto.Message) error {
	c.observe(msg)
	return c.Context.Push(mod, seq, obj, msg)
}

type unlockNotice struct {
	amount, balance uint64
	installed       bool
	unlock          int64
}

func TestHeroUnlockBeforeNotification(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"normal", "queue_full", "silent_add"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkHeroUnlockNotifications(t, mode)
		})
	}
}

func checkHeroUnlockNotifications(t *testing.T, mode string) {
	t.Helper()
	m, uc, store, _ := newHeroUnlockEnv(t, 0)
	var itemEvents []uint64
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		assert.Equal(t, []int64{testHero2PieceID}, life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs))
		balances := life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)
		assert.Len(t, balances, 1)
		itemEvents = append(itemEvents, balances...)
		return nil
	})
	var notices []unlockNotice
	reply := new(unlockRecordingResponder)
	err := m.Execute(t.Context(), testHeroUID, reply, func(c life.Context) error {
		if mode == "queue_full" {
			if err := fillPlayerQueue(t, c); err != nil {
				return err
			}
		}
		u := c.(core.Context).User()
		ctx := heroNoticeContext{Context: c.(core.Context), observe: func(msg proto.Message) {
			n := unlockNotice{balance: u.Storage().Items[testHero2PieceID].Amount(), installed: u.HeroList().Heroes[testHero2ID] != nil}
			switch p := msg.(type) {
			case *climsg.SCPushItemUpdated:
				assert.Contains(t, p.Items, testHero2PieceID)
				n.amount = p.Items[testHero2PieceID]
			case *climsg.SCPushHeroUnlock:
				if assert.Len(t, p.Heroes, 1) {
					n.unlock = p.Heroes[0].Id
				}
			default:
				t.Errorf("unexpected push %T", msg)
			}
			notices = append(notices, n)
		}}
		return addHeroPieces(t, uc, ctx, mode == "silent_add")
	})
	require.NoError(t, err)
	want := []unlockNotice{{amount: 5, balance: 5}}
	if mode != "silent_add" {
		want = append(want, unlockNotice{amount: 6, installed: true})
	}
	want = append(want, unlockNotice{installed: true}, unlockNotice{installed: true, unlock: 2}, unlockNotice{amount: 6, balance: 6, installed: true})
	require.Equal(t, want, notices)
	require.Len(t, reply.snapshot(), len(want))
	if mode == "queue_full" {
		require.Empty(t, itemEvents)
	} else {
		require.Equal(t, []uint64{5, 6, 0, 6}, itemEvents)
	}
	view := reloadHeroView(t, m)
	require.Equal(t, 2, view.heroCount)
	require.EqualValues(t, 6, view.items[testHero2PieceID])
	require.Equal(t, 1, store.saveCount())
}

func fillPlayerQueue(t *testing.T, c life.Context) error {
	t.Helper()
	for range constants.WorkerEventSize {
		if err := c.EmitEventFunc(func(life.Context) error { return nil }); err != nil {
			return err
		}
	}
	assert.ErrorContains(t, c.EmitEvent(core.EventStorageItemUpdated), "queue full")
	return nil
}

func addHeroPieces(t *testing.T, uc *HeroUseCase, ctx core.Context, silent bool) error {
	t.Helper()
	u := ctx.User()
	for i, amount := range []uint64{5, 1, 6} {
		prize, err := gamedata.TryNewItemPrize(testHero2PieceID, amount)
		if err != nil {
			return err
		}
		if err := uc.storageDo.Add(ctx, storagedo.WithItems(prize), storagedo.WithSilent(silent && i == 1)); err != nil {
			return err
		}
		assert.Equal(t, i > 0, u.HeroList().Heroes[testHero2ID] != nil)
		assert.Equal(t, []uint64{5, 0, 6}[i], u.Storage().Items[testHero2PieceID].Amount())
	}
	return nil
}

func TestHeroUpgradeBeforeNotification(t *testing.T) {
	t.Parallel()
	m, uc, _ := newHeroUpgradeEnv(t, 20, 2)
	var levels []int64
	err := m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
		u := c.(core.Context).User()
		ctx := heroNoticeContext{Context: c.(core.Context), observe: func(msg proto.Message) {
			levels = append(levels, u.HeroList().Heroes[testHeroID].Level)
			assert.Equal(t, map[int64]uint64{3: 0, 4: 0}, msg.(*climsg.SCPushItemUpdated).Items)
		}}
		sc, err := uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
		assert.Equal(t, climsg.SCHeroLevelUpgrade_Succeeded, sc.GetCode())
		return err
	})
	require.NoError(t, err)
	require.Equal(t, []int64{2}, levels)
}

type recoveryDueContext struct{ core.Context }

func (c recoveryDueContext) Now() time.Time { return c.Context.Now().Add(time.Minute) }

func TestHeroUpgradeRecoveryFailurePreservesEarlierChange(t *testing.T) {
	t.Parallel()
	m, uc, store := newHeroUpgradeEnv(t, 20, 2)
	reply := new(unlockRecordingResponder)
	err := m.Execute(t.Context(), testHeroUID, reply, func(c life.Context) error {
		ctx := recoveryDueContext{c.(core.Context)}
		u := ctx.User()
		u.Basic().Name = "earlier"
		ctx.Changed()
		temp := storageobj.NewStorage().(*storageobj.Storage)
		if err := temp.AddItem(gamedata.GetResourceItemData(testSteakItemID), 1); err != nil {
			return err
		}
		rec := temp.RecoveryInfos[testSteakItemID]
		rec.Id = testMissingID
		u.Storage().RecoveryInfos[testMissingID] = rec
		defer delete(u.Storage().RecoveryInfos, testMissingID)
		sc, err := uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
		assert.Equal(t, climsg.SCHeroLevelUpgrade_ErrUnspecified, sc.GetCode())
		return err
	})
	require.NoError(t, err)
	require.Empty(t, reply.snapshot())
	view := reloadHeroView(t, m)
	require.Equal(t, "earlier", view.basicName)
	require.EqualValues(t, 1, view.hero1Level)
	require.EqualValues(t, 20, view.items[testSteakItemID])
	require.EqualValues(t, 2, view.items[testHeroPieceItemID])
	require.Equal(t, 1, store.saveCount())
}

func TestHeroUnlockIgnoresUnrelatedAddAndReplayedEvent(t *testing.T) {
	t.Parallel()
	m, uc, store, _ := newHeroUnlockEnv(t, 6)
	var observed []int64
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		observed = append(observed, life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)...)
		return nil
	})
	prize, err := gamedata.TryNewItemPrize(testUnrelatedItemID, 1)
	require.NoError(t, err)
	reply := new(unlockRecordingResponder)
	err = m.Execute(t.Context(), testHeroUID, reply, func(c life.Context) error {
		if err := uc.storageDo.Add(c.(core.Context), storagedo.WithItems(prize)); err != nil {
			return err
		}
		return c.EmitEvent(core.EventStorageItemUpdated,
			life.With(core.ArgKeyStorageItemIDs, []int64{testHero2PieceID}),
			life.With(core.ArgKeyStorageItemBalances, []uint64{6}))
	})
	require.NoError(t, err)
	require.Equal(t, []int64{testUnrelatedItemID, testHero2PieceID}, observed)
	require.Len(t, reply.snapshot(), 1)
	view := reloadHeroView(t, m)
	require.Equal(t, 1, view.heroCount)
	require.Equal(t, map[int64]uint64{testUnrelatedItemID: 1, testHero2PieceID: 6}, view.items)
	require.Equal(t, 1, store.saveCount())
}
