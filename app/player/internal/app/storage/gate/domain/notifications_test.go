package domain

import (
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
)

type recordedPush struct {
	mod int32
	seq int32
	obj int64
	msg proto.Message
}

type recordingResponder struct {
	mu     sync.Mutex
	pushes []recordedPush
}

func (r *recordingResponder) Push(mod, seq int32, obj int64, body proto.Message) error {
	r.mu.Lock()
	r.pushes = append(r.pushes, recordedPush{mod: mod, seq: seq, obj: obj, msg: body})
	r.mu.Unlock()
	return nil
}

func (*recordingResponder) Reply(xnet.TunnelMessage) error { return nil }

func (r *recordingResponder) snapshot() []recordedPush {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pushes)
}

type fixedNowContext struct {
	core.Context
	now     time.Time
	observe func(mod, seq int32, msg proto.Message)
}

func (c fixedNowContext) Now() time.Time {
	if !c.now.IsZero() {
		return c.now
	}
	return c.Context.Now()
}

func (c fixedNowContext) Push(mod, seq int32, obj int64, msg proto.Message) error {
	if c.observe != nil {
		c.observe(mod, seq, msg)
	}
	return c.Context.Push(mod, seq, obj, msg)
}

type itemEventRecord struct {
	ids      []int64
	balances []uint64
}

func TestOnItemsAddedSyncOrderFrozenSnapshotsAndQueueFull(t *testing.T) {
	t.Parallel()
	loadCatalog()
	for _, mode := range []string{"normal", "silent_add", "queue_full"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkAddition(t, mode)
		})
	}
}

func checkAddition(t *testing.T, mode string) {
	t.Helper()
	m, row := storageManager(t, bson.M{})
	do := NewStorageDomain(slogDiscard())
	cost, err := gamedata.TryNewCosts(map[int64]uint64{5: 6})
	require.NoError(t, err)
	var events []itemEventRecord
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		events = append(events, itemEventRecord{ids: life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs), balances: life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)})
		return nil
	})
	var derived, finished bool
	var pushes [][2]uint64
	do.OnItemsAdded(func(ctx core.Context, ids []int64) func() {
		assert.False(t, derived, "a debit must not trigger another addition")
		assert.Equal(t, []int64{5}, ids)
		if do.CanCost(ctx, cost) != nil {
			return nil
		}
		notify, err := do.Spend(ctx, cost)
		if !assert.NoError(t, err) || !assert.NotNil(t, notify) {
			return nil
		}
		derived = true
		return func() {
			notify()
			finished = true
		}
	})
	reply := new(recordingResponder)
	err = m.Execute(t.Context(), 17, reply, func(c life.Context) error {
		if mode == "queue_full" {
			for range constants.WorkerEventSize {
				if err := c.EmitEventFunc(func(life.Context) error { return nil }); err != nil {
					return err
				}
			}
			assert.ErrorContains(t, c.EmitEvent(core.EventStorageItemUpdated), "queue full")
		}
		u := c.(core.Context).User()
		ctx := fixedNowContext{Context: c.(core.Context), observe: func(mod, seq int32, msg proto.Message) {
			assert.Equal(t, int32(climod.ModuleID_Storage), mod)
			assert.Equal(t, int32(cliseq.StorageSeq_PushItemUpdated), seq)
			assert.False(t, finished)
			assert.Equal(t, len(pushes) > 0, derived)
			pushes = append(pushes, [2]uint64{msg.(*climsg.SCPushItemUpdated).Items[5], u.Storage().Items[5].Amount()})
		}}
		for i, n := range []uint64{5, 1} {
			prize, err := gamedata.TryNewItemPrize(5, n)
			if err != nil {
				return err
			}
			if err := do.Add(ctx, WithItems(prize), WithSilent(mode == "silent_add" && i == 1)); err != nil {
				return err
			}
			assert.Equal(t, i == 1, finished)
			assert.Equal(t, []uint64{5, 0}[i], u.Storage().Items[5].Amount())
		}
		return nil
	})
	require.NoError(t, err)
	want := [][2]uint64{{5, 5}, {6, 0}, {0, 0}}
	if mode == "silent_add" {
		want = [][2]uint64{{5, 5}, {0, 0}}
	}
	require.Equal(t, want, pushes)
	require.Len(t, reply.snapshot(), len(want))
	if mode == "queue_full" {
		require.Empty(t, events)
	} else {
		require.Equal(t, []itemEventRecord{
			{ids: []int64{5}, balances: []uint64{5}},
			{ids: []int64{5}, balances: []uint64{6}},
			{ids: []int64{5}, balances: []uint64{0}},
		}, events)
	}
	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	reloaded, _ := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{5: 0}, reloaded)
}

func TestUsePackSyncOnItemsAddedAndNoRollbackOnHookNoop(t *testing.T) {
	t.Parallel()
	loadCatalog()

	packPrizes, err := gamedata.TryNewItemPrizes(map[int64]uint64{1: 10, 5: 6})
	require.NoError(t, err)
	cost6, err := gamedata.TryNewCosts(map[int64]uint64{5: 6})
	require.NoError(t, err)

	t.Run("pack_triggers_sync_spend_with_frozen_outer_snapshot", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{"packs": bson.M{"1": int64(1)}})
		do := NewStorageDomain(slogDiscard())
		packData := localDeterministicPack(t, gamedata.GetResourcePackData(1), packPrizes)

		var (
			eventMu    sync.Mutex
			itemEvents []itemEventRecord
			packEvents [][]int64
		)
		m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			itemEvents = append(itemEvents, itemEventRecord{
				ids:      slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)),
				balances: slices.Clone(life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)),
			})
			eventMu.Unlock()
			return nil
		})
		m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			packEvents = append(packEvents, slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs)))
			eventMu.Unlock()
			return nil
		})

		var derived bool
		do.OnItemsAdded(func(ctx core.Context, itemIDs []int64) func() {
			if derived || !slices.Contains(itemIDs, 5) {
				return nil
			}
			notify, spendErr := do.Spend(ctx, cost6)
			if !assert.NoError(t, spendErr) {
				return nil
			}
			derived = true
			return notify
		})

		responder := new(recordingResponder)
		var (
			gotPrizes  *gamedata.ItemPrizes
			memItems   map[int64]uint64
			memDerived bool
		)
		err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := c.(core.Context)
			var useErr error
			gotPrizes, useErr = do.UsePack(ctx, packData)
			if useErr != nil {
				return useErr
			}
			memDerived = derived
			memItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
			return nil
		})
		require.NoError(t, err)
		require.True(t, memDerived)
		require.Equal(t, map[int64]uint64{1: 10, 5: 6}, prizesMap(gotPrizes))
		require.Equal(t, map[int64]uint64{1: 10, 5: 0}, memItems)

		pushes := responder.snapshot()
		require.Len(t, pushes, 2)
		outerMsg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Equal(t, map[int64]uint64{1: 10, 5: 6}, outerMsg.Items)
		require.Equal(t, map[int64]uint64{1: 0}, outerMsg.Packs)
		innerMsg, ok := pushes[1].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Equal(t, map[int64]uint64{5: 0}, innerMsg.Items)
		require.Empty(t, innerMsg.Packs)

		eventMu.Lock()
		gotItemEvents := slices.Clone(itemEvents)
		gotPackEvents := slices.Clone(packEvents)
		eventMu.Unlock()
		require.Len(t, gotItemEvents, 2)
		require.Equal(t, map[int64]uint64{1: 10, 5: 6}, eventRecordMap(t, gotItemEvents[0]))
		require.Equal(t, map[int64]uint64{5: 0}, eventRecordMap(t, gotItemEvents[1]))
		require.Equal(t, [][]int64{{1}}, gotPackEvents)

		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{1: 10, 5: 0}, reloadItems)
		require.Empty(t, reloadPacks)
	})

	t.Run("pack_prizes_not_rolled_back_when_hook_skips", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{"packs": bson.M{"1": int64(1)}})
		do := NewStorageDomain(slogDiscard())
		packData := localDeterministicPack(t, gamedata.GetResourcePackData(1), packPrizes)

		var hookCalls int
		do.OnItemsAdded(func(_ core.Context, _ []int64) func() {
			hookCalls++
			return nil
		})

		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			_, useErr := do.UsePack(c.(core.Context), packData)
			return useErr
		})
		require.NoError(t, err)
		require.Equal(t, 1, hookCalls)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{1: 10, 5: 6}, reloadItems)
		require.Empty(t, reloadPacks)
	})
}

func TestOnItemsAddedNotTriggeredOnSpendCostPackOnlyOrSubAfterUpdate(t *testing.T) {
	t.Parallel()
	loadCatalog()

	m, _ := storageManager(t, bson.M{"items": bson.M{"1": int64(20)}})
	do := NewStorageDomain(slogDiscard())

	var (
		hookCalls  int
		itemEvents int
		packEvents int
	)
	do.OnItemsAdded(func(_ core.Context, _ []int64) func() {
		hookCalls++
		return nil
	})
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
		itemEvents++
		return nil
	})
	m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, _ *life.EventArg) error {
		packEvents++
		return nil
	})

	packPrize, err := gamedata.TryNewPackPrize(1, 2)
	require.NoError(t, err)
	cost2, err := gamedata.TryNewCosts(map[int64]uint64{1: 2})
	require.NoError(t, err)

	err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := c.(core.Context)
		if err := do.Add(ctx, WithPacks(packPrize)); err != nil {
			return err
		}
		notify, err := do.Spend(ctx, cost2)
		if err != nil {
			return err
		}
		if notify != nil {
			notify()
		}
		if err := do.Cost(ctx, cost2); err != nil {
			return err
		}
		subInfo := object.NewUpdateInfo(ctx.Now(), object.UpdateTypeSub)
		subInfo.AddItem(gamedata.GetResourceItemData(1), 1)
		do.AfterUpdate(ctx, subInfo, 0, false)
		return nil
	})
	require.NoError(t, err)
	require.Zero(t, hookCalls)
	require.Equal(t, 1, packEvents)
	require.Equal(t, 3, itemEvents)
}

func TestSpendContractValidationFrozenNotifyAndNoRecover(t *testing.T) {
	t.Parallel()
	loadCatalog()

	t.Run("insufficient_and_duplicate_cost_do_not_mutate", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{"items": bson.M{"3": int64(20), "4": int64(1)}})
		do := NewStorageDomain(slogDiscard())

		upgradeCost, err := gamedata.TryNewCosts(map[int64]uint64{3: 20, 4: 2})
		require.NoError(t, err)
		dupCost := gamedata.NewCosts(
			gamedata.NewItemCost(gamedata.GetResourceItemData(3), 15),
			gamedata.NewItemCost(gamedata.GetResourceItemData(3), 10),
		)

		var events int
		m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
			events++
			return nil
		})
		responder := new(recordingResponder)

		var (
			errUpgrade, errDup error
			notify1, notify2   func()
			dirty              bool
			memItems           map[int64]uint64
		)
		err = m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := c.(core.Context)
			notify1, errUpgrade = do.Spend(ctx, upgradeCost)
			notify2, errDup = do.Spend(ctx, dupCost)
			dirty, _ = ctx.Changes()
			memItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
			return nil
		})
		require.NoError(t, err)
		require.ErrorIs(t, errUpgrade, zerrors.ErrCostInsufficient)
		require.ErrorIs(t, errDup, zerrors.ErrCostInsufficient)
		require.Nil(t, notify1)
		require.Nil(t, notify2)
		require.False(t, dirty)
		require.Equal(t, map[int64]uint64{3: 20, 4: 1}, memItems)
		require.Zero(t, events)
		require.Empty(t, responder.snapshot())
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
	})

	t.Run("frozen_notify_and_no_implicit_recover", func(t *testing.T) {
		t.Parallel()
		baseTime := time.Unix(1_700_000_000, 0)
		m, row := storageManager(t, bson.M{
			"items":          bson.M{"3": int64(20), "4": int64(2)},
			"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": baseTime.Unix()}},
		})
		do := NewStorageDomain(slogDiscard())
		upgradeCost, err := gamedata.TryNewCosts(map[int64]uint64{3: 20, 4: 2})
		require.NoError(t, err)

		var (
			eventMu    sync.Mutex
			itemEvents []itemEventRecord
		)
		m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			itemEvents = append(itemEvents, itemEventRecord{
				ids:      slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)),
				balances: slices.Clone(life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)),
			})
			eventMu.Unlock()
			return nil
		})

		responder := new(recordingResponder)
		var (
			dirty, immediate     bool
			pushesBeforeNotify   int
			recUpdatedAfterSpend int64
			balanceAfterSpend    map[int64]uint64
		)
		err = m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := fixedNowContext{Context: c.(core.Context), now: baseTime.Add(time.Minute)}
			notify, spendErr := do.Spend(ctx, upgradeCost)
			if spendErr != nil {
				return spendErr
			}
			dirty, immediate = ctx.Changes()
			pushesBeforeNotify = len(responder.snapshot())
			st := ctx.User().Storage().EncodeClient()
			balanceAfterSpend = maps.Clone(st.Items)
			recUpdatedAfterSpend = st.RecoveryInfos[3].UpdatedAt

			// Mutate item 3 before invoking notify; notify must still report frozen {3:0, 4:0}.
			if err := ctx.User().Storage().AddItem(gamedata.GetResourceItemData(3), 9); err != nil {
				return err
			}
			if assert.NotNil(t, notify) {
				notify()
			}
			return nil
		})
		require.NoError(t, err)
		require.True(t, dirty)
		require.False(t, immediate)
		require.Zero(t, pushesBeforeNotify)
		require.Equal(t, map[int64]uint64{3: 0, 4: 0}, balanceAfterSpend)
		require.Equal(t, baseTime.Unix(), recUpdatedAfterSpend)

		pushes := responder.snapshot()
		require.Len(t, pushes, 1)
		pushed, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Equal(t, map[int64]uint64{3: 0, 4: 0}, pushed.Items)

		eventMu.Lock()
		gotEvents := slices.Clone(itemEvents)
		eventMu.Unlock()
		require.Len(t, gotEvents, 1)
		require.Equal(t, map[int64]uint64{3: 0, 4: 0}, eventRecordMap(t, gotEvents[0]))
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	})
}

func TestCostAndAddRecoverErrorStopsWithoutPartialTimestamp(t *testing.T) {
	t.Parallel()
	loadCatalog()

	baseTime := time.Unix(1_700_000_000, 0)
	dueTime := baseTime.Add(time.Minute)

	for _, op := range []string{"cost_clean", "cost_with_prior_dirty", "add_clean"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			m, row := storageManager(t, bson.M{
				"items":          bson.M{"3": int64(20)},
				"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": baseTime.Unix()}},
			})
			do := NewStorageDomain(slogDiscard())

			var events int
			m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
				events++
				return nil
			})
			responder := new(recordingResponder)

			cost5, err := gamedata.TryNewCosts(map[int64]uint64{3: 5})
			require.NoError(t, err)
			prize1, err := gamedata.TryNewItemPrize(1, 5)
			require.NoError(t, err)

			var (
				opErr     error
				dirty     bool
				rec3At    int64
				recBadAt  int64
				recZeroAt int64
				memItems  map[int64]uint64
			)
			err = m.Execute(t.Context(), 17, responder, func(c life.Context) error {
				ctx := fixedNowContext{Context: c.(core.Context), now: dueTime}
				u := ctx.User()
				if op == "cost_with_prior_dirty" {
					u.Basic().Name = "prior-change"
					ctx.Changed()
				}

				// Add an invalid due recovery and a zero-timestamp recovery alongside valid item 3.
				badRec := newTestRecoveryInfo(t, 3, baseTime)
				badRec.Id = 999999
				u.Storage().RecoveryInfos[999999] = badRec
				zeroRec := newTestRecoveryInfo(t, 3, time.Time{})
				zeroRec.Id = 2
				u.Storage().RecoveryInfos[2] = zeroRec
				defer func() {
					delete(u.Storage().RecoveryInfos, 999999)
					delete(u.Storage().RecoveryInfos, 2)
				}()

				if op == "add_clean" {
					opErr = do.Add(ctx, WithItems(prize1))
				} else {
					opErr = do.Cost(ctx, cost5)
				}

				dirty, _ = ctx.Changes()
				st := u.Storage().EncodeClient()
				memItems = maps.Clone(st.Items)
				rec3At = st.RecoveryInfos[3].UpdatedAt
				recBadAt = st.RecoveryInfos[999999].UpdatedAt
				recZeroAt = st.RecoveryInfos[2].UpdatedAt
				return nil
			})
			require.NoError(t, err)
			require.ErrorIs(t, opErr, zerrors.ErrGameDataNotFound)
			require.Equal(t, map[int64]uint64{3: 20}, memItems)
			require.Equal(t, baseTime.Unix(), rec3At, "valid recovery timestamp must not advance on failed Recover")
			require.Equal(t, baseTime.Unix(), recBadAt, "invalid recovery timestamp must not advance on failed Recover")
			require.Equal(t, time.Time{}.Unix(), recZeroAt, "zero recovery timestamp must not advance on failed Recover")
			require.Zero(t, events)
			require.Empty(t, responder.snapshot())

			if op == "cost_with_prior_dirty" {
				require.True(t, dirty)
				require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
			} else {
				require.False(t, dirty)
				require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
			}
		})
	}
}

func TestCostPreservesValidRecoverOnInsufficientSpendAndNoRecoverRecursion(t *testing.T) {
	t.Parallel()
	loadCatalog()

	baseTime := time.Unix(1_700_000_000, 0)
	dueTime := baseTime.Add(time.Minute) // item 3 recovers 60 * 0.1 = 6

	t.Run("valid_recover_preserved_when_cost_insufficient", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items":          bson.M{"3": int64(10)},
			"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": baseTime.Unix()}},
		})
		do := NewStorageDomain(slogDiscard())
		cost20, err := gamedata.TryNewCosts(map[int64]uint64{3: 20})
		require.NoError(t, err)

		var (
			eventMu    sync.Mutex
			itemEvents []itemEventRecord
		)
		m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			itemEvents = append(itemEvents, itemEventRecord{
				ids:      slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)),
				balances: slices.Clone(life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances)),
			})
			eventMu.Unlock()
			return nil
		})
		responder := new(recordingResponder)

		var costErr error
		err = m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := fixedNowContext{Context: c.(core.Context), now: dueTime}
			costErr = do.Cost(ctx, cost20)
			return nil
		})
		require.NoError(t, err)
		require.ErrorIs(t, costErr, zerrors.ErrCostInsufficient)
		// Silent recover does not push to client, and failed Spend does not push.
		require.Empty(t, responder.snapshot())

		eventMu.Lock()
		gotEvents := slices.Clone(itemEvents)
		eventMu.Unlock()
		require.Equal(t, []itemEventRecord{{ids: []int64{3}, balances: []uint64{16}}}, gotEvents)

		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		var reloadedUpdatedAt int64
		var reloadedItems map[int64]uint64
		err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			st := c.(core.Context).User().Storage().EncodeClient()
			reloadedItems = maps.Clone(st.Items)
			reloadedUpdatedAt = st.RecoveryInfos[3].UpdatedAt
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, map[int64]uint64{3: 16}, reloadedItems)
		require.Equal(t, dueTime.Unix(), reloadedUpdatedAt)
	})

	t.Run("recover_commits_once_and_clock_skew_is_noop", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items":          bson.M{"3": int64(10)},
			"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": baseTime.Unix()}},
		})
		do := NewStorageDomain(slogDiscard())

		var events int
		m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
			events++
			return nil
		})

		// First try clock skew (now < updatedAt): must be a clean no-op.
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := fixedNowContext{Context: c.(core.Context), now: baseTime.Add(-time.Minute)}
			if err := do.Recover(ctx); err != nil {
				return err
			}
			dirty, _ := ctx.Changes()
			assert.False(t, dirty)
			assert.Equal(t, uint64(10), ctx.User().Storage().Items[3].Amount())
			assert.Equal(t, baseTime.Unix(), ctx.User().Storage().EncodeClient().RecoveryInfos[3].UpdatedAt)
			return nil
		})
		require.NoError(t, err)
		require.Zero(t, events)
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

		// Next run Recover twice at dueTime: commits once and second call is a clean no-op.
		err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := fixedNowContext{Context: c.(core.Context), now: dueTime}
			if err := do.Recover(ctx); err != nil {
				return err
			}
			if err := do.Recover(ctx); err != nil {
				return err
			}
			assert.Equal(t, uint64(16), ctx.User().Storage().Items[3].Amount())
			assert.Equal(t, dueTime.Unix(), ctx.User().Storage().EncodeClient().RecoveryInfos[3].UpdatedAt)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, events)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	})
	t.Run("zero_timestamp_commits_when_valid", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{"items": bson.M{"3": int64(10)}})
		do := NewStorageDomain(slogDiscard())

		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := fixedNowContext{Context: c.(core.Context), now: dueTime}
			ctx.User().Storage().RecoveryInfos[3] = newTestRecoveryInfo(t, 3, time.Time{})
			if err := do.Recover(ctx); err != nil {
				return err
			}
			dirty, _ := ctx.Changes()
			assert.True(t, dirty)
			assert.Equal(t, uint64(10), ctx.User().Storage().Items[3].Amount())
			assert.Equal(t, dueTime.Unix(), ctx.User().Storage().EncodeClient().RecoveryInfos[3].UpdatedAt)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	})
}

func slogDiscard() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func eventRecordMap(t *testing.T, rec itemEventRecord) map[int64]uint64 {
	t.Helper()
	require.Len(t, rec.balances, len(rec.ids))
	out := make(map[int64]uint64, len(rec.ids))
	for i, id := range rec.ids {
		out[id] = rec.balances[i]
	}
	return out
}

func newTestRecoveryInfo(t *testing.T, itemID int64, updatedAt time.Time) *object.RecoveryInfo {
	t.Helper()
	st := object.NewStorage().(*object.Storage)
	require.NoError(t, st.AddItem(gamedata.GetResourceItemData(itemID), 1))
	rec := st.RecoveryInfos[itemID]
	require.NotNil(t, rec)
	rec.CommitRecover(updatedAt)
	return rec
}
