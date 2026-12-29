package domain

import (
	"maps"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSubPackPartialDepleteAndOverMax(t *testing.T) {
	t.Parallel()

	t.Run("partial_preserves_same_id_item_and_skips_prize_draw", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items":          bson.M{"1": int64(7), "2": int64(11), "3": int64(10), "5": int64(3)},
			"packs":          bson.M{"1": int64(10)},
			"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": int64(1000)}},
		})
		var (
			eventMu      sync.Mutex
			packEvents   [][]int64
			itemEvents   int
			onItemsAdded int
		)
		m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			packEvents = append(packEvents, slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs)))
			eventMu.Unlock()
			return nil
		})
		m.RegisterEvent(core.EventStorageItemUpdated, func(core.Context, *life.EventArg) error {
			eventMu.Lock()
			itemEvents++
			eventMu.Unlock()
			return nil
		})

		do := NewStorageDomain(slogDiscard())
		do.OnItemsAdded(func(core.Context, []int64) func() {
			onItemsAdded++
			return nil
		})
		packData := gamedata.GetResourcePackData(1)
		responder := new(recordingResponder)

		var (
			subErr           error
			dirty, immediate bool
			memItems         map[int64]uint64
			memPacks         map[int64]uint64
		)
		err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := c.(core.Context)
			subErr = do.SubPack(ctx, packData, 3)
			dirty, immediate = ctx.Changes()
			st := ctx.User().Storage().EncodeClient()
			memItems = maps.Clone(st.Items)
			memPacks = maps.Clone(st.Packs)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, subErr)
		require.True(t, dirty)
		require.False(t, immediate)
		require.Equal(t, map[int64]uint64{1: 7, 2: 11, 3: 10, 5: 3}, memItems)
		require.Equal(t, map[int64]uint64{1: 7}, memPacks)
		require.Zero(t, onItemsAdded)

		pushes := responder.snapshot()
		require.Len(t, pushes, 1)
		require.Equal(t, int32(climod.ModuleID_Storage), pushes[0].mod)
		require.Equal(t, int32(cliseq.StorageSeq_PushItemUpdated), pushes[0].seq)
		require.Equal(t, int64(17), pushes[0].obj)
		msg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Empty(t, msg.Items)
		require.Equal(t, map[int64]uint64{1: 7}, msg.Packs)

		eventMu.Lock()
		require.Equal(t, [][]int64{{1}}, packEvents)
		require.Zero(t, itemEvents)
		eventMu.Unlock()

		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, int64(2), row.token.Epoch)
		require.Equal(t, map[int64]uint64{1: 7, 2: 11, 3: 10, 5: 3}, reloadItems)
		require.Equal(t, map[int64]uint64{1: 7}, reloadPacks)
	})

	t.Run("deplete_deletes_pack_and_notifies_zero", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"1": int64(7)},
			"packs": bson.M{"1": int64(5)},
		})
		var (
			eventMu      sync.Mutex
			packEvents   [][]int64
			packDeleted  bool
			itemEvents   int
			onItemsAdded int
		)
		m.RegisterEvent(core.EventStoragePackUpdated, func(ctx core.Context, arg *life.EventArg) error {
			eventMu.Lock()
			packEvents = append(packEvents, slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs)))
			_, exists := ctx.User().Storage().Packs[1]
			packDeleted = !exists
			eventMu.Unlock()
			return nil
		})
		m.RegisterEvent(core.EventStorageItemUpdated, func(core.Context, *life.EventArg) error {
			eventMu.Lock()
			itemEvents++
			eventMu.Unlock()
			return nil
		})

		do := NewStorageDomain(slogDiscard())
		do.OnItemsAdded(func(core.Context, []int64) func() {
			onItemsAdded++
			return nil
		})
		packData := gamedata.GetResourcePackData(1)
		responder := new(recordingResponder)

		var (
			subErr   error
			hasPack  bool
			dirty    bool
			memItems map[int64]uint64
			memPacks map[int64]uint64
		)
		err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := c.(core.Context)
			subErr = do.SubPack(ctx, packData, 5)
			dirty, _ = ctx.Changes()
			_, hasPack = ctx.User().Storage().Packs[1]
			st := ctx.User().Storage().EncodeClient()
			memItems = maps.Clone(st.Items)
			memPacks = maps.Clone(st.Packs)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, subErr)
		require.True(t, dirty)
		require.False(t, hasPack)
		require.Equal(t, map[int64]uint64{1: 7}, memItems)
		require.Empty(t, memPacks)
		require.Zero(t, onItemsAdded)

		pushes := responder.snapshot()
		require.Len(t, pushes, 1)
		msg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Empty(t, msg.Items)
		require.Equal(t, map[int64]uint64{1: 0}, msg.Packs)

		eventMu.Lock()
		require.Equal(t, [][]int64{{1}}, packEvents)
		require.True(t, packDeleted)
		require.Zero(t, itemEvents)
		eventMu.Unlock()

		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{1: 7}, reloadItems)
		require.Empty(t, reloadPacks)
	})

	t.Run("over_max_snapshot_deducts_and_depletes", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"1": int64(9)},
			"packs": bson.M{"1": int64(150)},
		})
		do := NewStorageDomain(slogDiscard())
		packData := gamedata.GetResourcePackData(1)
		require.Equal(t, uint64(100), packData.Max())
		responder := new(recordingResponder)

		err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
			ctx := c.(core.Context)
			if err := do.SubPack(ctx, packData, 50); err != nil {
				return err
			}
			return do.SubPack(ctx, packData, 100)
		})
		require.NoError(t, err)

		pushes := responder.snapshot()
		require.Len(t, pushes, 2)
		first, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Empty(t, first.Items)
		require.Equal(t, map[int64]uint64{1: 100}, first.Packs)
		second, ok := pushes[1].msg.(*climsg.SCPushItemUpdated)
		require.True(t, ok)
		require.Empty(t, second.Items)
		require.Equal(t, map[int64]uint64{1: 0}, second.Packs)

		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{1: 9}, reloadItems)
		require.Empty(t, reloadPacks)
	})
}

func TestSubPackErrorsPreserveStateAndErrorTypes(t *testing.T) {
	t.Parallel()
	loadCatalog()
	packData := gamedata.GetResourcePackData(1)

	for _, tc := range []struct {
		name      string
		storage   bson.M
		packData  *gamedata.ResourcePackData
		amount    uint64
		wantErr   error
		wantItems map[int64]uint64
		wantPacks map[int64]uint64
	}{
		{
			name:      "nil_pack_data",
			storage:   bson.M{"items": bson.M{"1": int64(7)}, "packs": bson.M{"1": int64(5)}},
			packData:  nil,
			amount:    1,
			wantErr:   zerrors.ErrGameDataNotFound,
			wantItems: map[int64]uint64{1: 7},
			wantPacks: map[int64]uint64{1: 5},
		},
		{
			name:      "zero_amount",
			storage:   bson.M{"items": bson.M{"1": int64(7)}, "packs": bson.M{"1": int64(5)}},
			packData:  packData,
			amount:    0,
			wantErr:   zerrors.ErrEmptyPrize,
			wantItems: map[int64]uint64{1: 7},
			wantPacks: map[int64]uint64{1: 5},
		},
		{
			name:      "missing_pack",
			storage:   bson.M{"items": bson.M{"1": int64(7)}},
			packData:  packData,
			amount:    1,
			wantErr:   zerrors.ErrGameDataNotFound,
			wantItems: map[int64]uint64{1: 7},
			wantPacks: map[int64]uint64{},
		},
		{
			name:      "insufficient_adjacent",
			storage:   bson.M{"items": bson.M{"1": int64(7)}, "packs": bson.M{"1": int64(5)}},
			packData:  packData,
			amount:    6,
			wantErr:   zerrors.ErrCostInsufficient,
			wantItems: map[int64]uint64{1: 7},
			wantPacks: map[int64]uint64{1: 5},
		},
		{
			name:      "insufficient_max_uint64",
			storage:   bson.M{"items": bson.M{"1": int64(7)}, "packs": bson.M{"1": int64(5)}},
			packData:  packData,
			amount:    math.MaxUint64,
			wantErr:   zerrors.ErrCostInsufficient,
			wantItems: map[int64]uint64{1: 7},
			wantPacks: map[int64]uint64{1: 5},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, row := storageManager(t, tc.storage)
			var (
				eventMu      sync.Mutex
				events       int
				onItemsAdded int
			)
			m.RegisterEvent(core.EventStoragePackUpdated, func(core.Context, *life.EventArg) error {
				eventMu.Lock()
				events++
				eventMu.Unlock()
				return nil
			})
			m.RegisterEvent(core.EventStorageItemUpdated, func(core.Context, *life.EventArg) error {
				eventMu.Lock()
				events++
				eventMu.Unlock()
				return nil
			})

			do := NewStorageDomain(slogDiscard())
			do.OnItemsAdded(func(core.Context, []int64) func() {
				onItemsAdded++
				return nil
			})
			responder := new(recordingResponder)

			var (
				subErr           error
				dirty, immediate bool
			)
			err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
				ctx := c.(core.Context)
				subErr = do.SubPack(ctx, tc.packData, tc.amount)
				dirty, immediate = ctx.Changes()
				return nil
			})
			require.NoError(t, err)
			require.ErrorIs(t, subErr, tc.wantErr)
			require.False(t, dirty)
			require.False(t, immediate)
			require.Empty(t, responder.snapshot())
			require.Zero(t, onItemsAdded)

			eventMu.Lock()
			require.Zero(t, events)
			eventMu.Unlock()

			require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
			reloadItems, reloadPacks := snapshotStorage(t, m)
			require.Equal(t, tc.wantItems, reloadItems)
			require.Equal(t, tc.wantPacks, reloadPacks)
		})
	}
}
