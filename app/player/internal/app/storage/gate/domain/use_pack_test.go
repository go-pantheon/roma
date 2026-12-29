package domain

import (
	"log/slog"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func prizesMap(prizes *gamedata.ItemPrizes) map[int64]uint64 {
	out := make(map[int64]uint64)
	if prizes == nil {
		return out
	}
	for _, p := range prizes.Items() {
		out[p.Data().Id()] += p.Amount()
	}
	return out
}

func fixedPackLowerBound(t *testing.T, packData *gamedata.ResourcePackData, count uint64) map[int64]uint64 {
	t.Helper()
	require.NotNil(t, packData)
	bound := make(map[int64]uint64, len(packData.ItemsItemPrizes.Items()))
	for _, p := range packData.ItemsItemPrizes.Items() {
		bound[p.Data().Id()] += p.Amount() * count
	}
	require.NotEmpty(t, bound)
	return bound
}

func snapshotStorage(t *testing.T, m *core.Manager) (items, packs map[int64]uint64) {
	t.Helper()
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		st := c.(core.Context).User().Storage().EncodeClient()
		items = maps.Clone(st.Items)
		packs = maps.Clone(st.Packs)
		return nil
	})
	require.NoError(t, err)
	return items, packs
}

func localDeterministicPack(t *testing.T, base *gamedata.ResourcePackData, items *gamedata.ItemPrizes) *gamedata.ResourcePackData {
	t.Helper()
	radios, err := gamedata.TryNewRadioPrizes(nil)
	require.NoError(t, err)
	weights, err := gamedata.TryNewGroupWeights([]uint64{1})
	require.NoError(t, err)
	return &gamedata.ResourcePackData{
		ResourcePackDataGen: &gamedata.ResourcePackDataGen{
			PackDataBaseGen:         base.PackDataBaseGen,
			ItemsItemPrizes:         items,
			RadiosRadioPrizes:       radios,
			GroupWeightGroupWeights: weights,
		},
	}
}

func TestUsePackMultiPackCheckpointAndReload(t *testing.T) {
	t.Parallel()
	const count uint64 = 3
	m, row := storageManager(t, bson.M{
		"items": bson.M{"1": int64(25), "3": int64(7)},
		"packs": bson.M{"1": int64(count)},
	})
	var (
		packEventIDs []int64
		itemEventIDs []int64
		packAtEvent  bool
	)
	m.RegisterEvent(core.EventStoragePackUpdated, func(ctx core.Context, arg *life.EventArg) error {
		packEventIDs = slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs))
		packAtEvent = ctx.User().Storage().Packs[1] == nil
		return nil
	})
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		itemEventIDs = slices.Clone(life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs))
		return nil
	})

	do := NewStorageDomain(slog.Default())
	packData := gamedata.GetResourcePackData(1)
	bound := fixedPackLowerBound(t, packData, count)
	var groups []int64
	do.OnPackOpened(func(indices []int64) { groups = append(groups, indices...) })

	var (
		prizes           *gamedata.ItemPrizes
		useErr           error
		dirty, immediate bool
		memItems         map[int64]uint64
		memPacks         map[int64]uint64
	)
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := c.(core.Context)
		prizes, useErr = do.UsePack(ctx, packData)
		dirty, immediate = ctx.Changes()
		st := ctx.User().Storage().EncodeClient()
		memItems = maps.Clone(st.Items)
		memPacks = maps.Clone(st.Packs)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, useErr)
	require.True(t, dirty)
	require.False(t, immediate)

	require.Len(t, groups, int(count))
	for _, group := range groups {
		require.Contains(t, []int64{0, 1, 2}, group)
	}
	got := prizesMap(prizes)
	for id, minAmt := range bound {
		require.GreaterOrEqual(t, got[id], minAmt, "item %d below %d-pack fixed lower bound", id, count)
	}
	wantItems := map[int64]uint64{1: 25, 3: 7}
	for id, delta := range got {
		wantItems[id] += delta
	}
	require.Equal(t, wantItems, memItems)
	require.Empty(t, memPacks)
	require.Equal(t, []int64{1}, packEventIDs)
	require.True(t, packAtEvent)
	slices.Sort(itemEventIDs)
	require.Equal(t, slices.Sorted(maps.Keys(got)), itemEventIDs)

	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	reloadItems, reloadPacks := snapshotStorage(t, m)
	require.Equal(t, int64(2), row.token.Epoch)
	require.Equal(t, wantItems, reloadItems)
	require.Empty(t, reloadPacks)
}

func TestUsePackRejectsOverflowWithoutCapping(t *testing.T) {
	t.Parallel()
	const nearMax int64 = math.MaxInt64 - 50

	t.Run("clean_state_preserves_pack_and_balances", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"1": nearMax, "3": int64(7)},
			"packs": bson.M{"1": int64(1)},
		})
		var events int
		m.RegisterEvent(core.EventStoragePackUpdated, func(core.Context, *life.EventArg) error { events++; return nil })
		m.RegisterEvent(core.EventStorageItemUpdated, func(core.Context, *life.EventArg) error { events++; return nil })

		do := NewStorageDomain(slog.Default())
		packData := gamedata.GetResourcePackData(1)

		var (
			prizes           *gamedata.ItemPrizes
			useErr           error
			dirty, immediate bool
		)
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			prizes, useErr = do.UsePack(ctx, packData)
			dirty, immediate = ctx.Changes()
			return nil
		})
		require.NoError(t, err)
		require.Error(t, useErr)
		require.ErrorIs(t, useErr, zerrors.ErrStorageItemCapacity)
		require.Nil(t, prizes)
		require.False(t, dirty)
		require.False(t, immediate)
		require.Zero(t, events)
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{1: uint64(nearMax), 3: 7}, reloadItems)
		require.Equal(t, map[int64]uint64{1: 1}, reloadPacks)
	})

	t.Run("prior_dirty_add_preserved_and_pack_kept", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"1": nearMax},
			"packs": bson.M{"1": int64(1)},
		})
		do := NewStorageDomain(slog.Default())
		packData := gamedata.GetResourcePackData(1)
		unrelated, err := gamedata.TryNewItemPrize(3, 5)
		require.NoError(t, err)

		var (
			addErr, useErr   error
			dirty, immediate bool
		)
		err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			addErr = do.Add(ctx, WithItems(unrelated))
			if addErr == nil {
				_, useErr = do.UsePack(ctx, packData)
			}
			dirty, immediate = ctx.Changes()
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, addErr)
		require.Error(t, useErr)
		require.True(t, dirty)
		require.False(t, immediate)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())

		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, int64(2), row.token.Epoch)
		require.Equal(t, map[int64]uint64{1: uint64(nearMax), 3: 5}, reloadItems)
		require.Equal(t, map[int64]uint64{1: 1}, reloadPacks)
	})
}

func TestUsePackRejectsAbnormalPackOverMax(t *testing.T) {
	t.Parallel()
	m, row := storageManager(t, bson.M{
		"items": bson.M{"3": int64(7)},
		"packs": bson.M{"1": int64(101)},
	})
	do := NewStorageDomain(slog.Default())
	packData := gamedata.GetResourcePackData(1)
	require.Equal(t, uint64(100), packData.Max())

	var (
		useErr           error
		dirty, immediate bool
		memPacks         map[int64]uint64
	)
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := c.(core.Context)
		_, useErr = do.UsePack(ctx, packData)
		dirty, immediate = ctx.Changes()
		memPacks = maps.Clone(ctx.User().Storage().EncodeClient().Packs)
		return nil
	})
	require.NoError(t, err)
	require.Error(t, useErr)
	require.NotErrorIs(t, useErr, zerrors.ErrStoragePackNotFound)
	require.False(t, dirty)
	require.False(t, immediate)
	require.Equal(t, map[int64]uint64{1: 101}, memPacks)
	require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

	reloadItems, reloadPacks := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{3: 7}, reloadItems)
	require.Equal(t, map[int64]uint64{1: 101}, reloadPacks)
}

func TestUsePackValidationBoundariesAndNoExtraRecover(t *testing.T) {
	t.Parallel()

	t.Run("missing_pack_and_nil_data", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{})
		do := NewStorageDomain(slog.Default())
		packData := gamedata.GetResourcePackData(1)

		var missingErr, nilErr error
		var dirty bool
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			_, missingErr = do.UsePack(ctx, packData)
			_, nilErr = do.UsePack(ctx, nil)
			dirty, _ = ctx.Changes()
			return nil
		})
		require.NoError(t, err)
		require.ErrorIs(t, missingErr, zerrors.ErrStoragePackNotFound)
		require.ErrorIs(t, nilErr, zerrors.ErrGameDataNotFound)
		require.False(t, dirty)
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
	})

	t.Run("empty_or_invalid_roll_rejected_without_consuming_pack", func(t *testing.T) {
		t.Parallel()
		loadCatalog()
		for _, tc := range []struct {
			name    string
			prizes  *gamedata.ItemPrizes
			wantErr error
		}{
			{"empty", gamedata.EmptyItemPrizes, zerrors.ErrEmptyPrize},
			{"nil_item_data", gamedata.NewItemPrizes(gamedata.NewItemPrize(nil, 1)), zerrors.ErrGameDataNotFound},
			{"zero_amount", gamedata.NewItemPrizes(gamedata.NewItemPrize(gamedata.GetResourceItemData(1), 0)), zerrors.ErrEmptyPrize},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				m, row := storageManager(t, bson.M{"packs": bson.M{"1": int64(2)}})
				do := NewStorageDomain(slog.Default())
				badPack := localDeterministicPack(t, gamedata.GetResourcePackData(1), tc.prizes)

				var useErr error
				var dirty bool
				err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
					ctx := c.(core.Context)
					_, useErr = do.UsePack(ctx, badPack)
					dirty, _ = ctx.Changes()
					return nil
				})
				require.NoError(t, err)
				require.ErrorIs(t, useErr, tc.wantErr)
				require.False(t, dirty)
				require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

				_, reloadPacks := snapshotStorage(t, m)
				require.Equal(t, map[int64]uint64{1: 2}, reloadPacks)
			})
		}
	})

	t.Run("multi_pack_checked_aggregation_overflow_rejected", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{"packs": bson.M{"1": int64(2)}})
		do := NewStorageDomain(slog.Default())
		halfPlusOne := gamedata.NewItemPrizes(gamedata.NewItemPrize(gamedata.GetResourceItemData(1), gamedata.DefaultMaxAmount/2+1))
		hugePack := localDeterministicPack(t, gamedata.GetResourcePackData(1), halfPlusOne)

		var useErr error
		var dirty bool
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			_, useErr = do.UsePack(ctx, hugePack)
			dirty, _ = ctx.Changes()
			return nil
		})
		require.NoError(t, err)
		require.Error(t, useErr)
		require.ErrorIs(t, useErr, zerrors.ErrStorageItemCapacity)
		require.False(t, dirty)
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Empty(t, reloadItems)
		require.Equal(t, map[int64]uint64{1: 2}, reloadPacks)
	})

	t.Run("does_not_trigger_extra_recover", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items":          bson.M{"3": int64(10)},
			"packs":          bson.M{"1": int64(1)},
			"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": int64(1000)}},
		})
		do := NewStorageDomain(slog.Default())
		packData := gamedata.GetResourcePackData(1)

		var useErr error
		var memSteak uint64
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			_, useErr = do.UsePack(ctx, packData)
			memSteak = ctx.User().Storage().Items[3].Amount()
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, useErr)
		require.Equal(t, uint64(10), memSteak)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())

		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, uint64(10), reloadItems[3])
		require.Empty(t, reloadPacks)
	})
}

func TestUsePackRejectsMisalignedGroupsBeforeDebit(t *testing.T) {
	t.Parallel()
	m, _ := storageManager(t, bson.M{"items": bson.M{"1": int64(25)}, "packs": bson.M{"1": int64(1)}})
	config := *gamedata.GetResourcePackData(1).ResourcePackDataGen
	config.GroupRadiosRadioPrizesList = config.GroupRadiosRadioPrizesList[:1]
	pack := &gamedata.ResourcePackData{ResourcePackDataGen: &config}
	do := NewStorageDomain(slog.Default())
	var drawErr error
	var opened bool
	do.OnPackOpened(func([]int64) { opened = true })
	var dirty bool
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		_, drawErr = do.UsePack(c.(core.Context), pack)
		dirty, _ = c.Changes()
		return nil
	})
	require.NoError(t, err)
	require.Error(t, drawErr)
	require.NotErrorIs(t, drawErr, zerrors.ErrStorageItemCapacity)
	require.False(t, opened)
	require.False(t, dirty)
	items, packs := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{1: 25}, items)
	require.Equal(t, map[int64]uint64{1: 1}, packs)
}

func TestUsePackIndependentRadioDrawsOverflowRejectsWholeBatch(t *testing.T) {
	t.Parallel()
	loadCatalog()

	item2Max := gamedata.GetResourceItemData(2).Max()
	item4Max := gamedata.GetResourceItemData(4).Max()
	item2Start := item2Max - 18*200
	item4Start := item4Max - 10

	buildRadio2Pack := func(draws uint64) *gamedata.ResourcePackData {
		t.Helper()
		weights, err := gamedata.TryNewGroupWeights([]uint64{1})
		require.NoError(t, err)
		radios, err := gamedata.TryNewRadioPrizes(map[int64]uint64{2: draws})
		require.NoError(t, err)
		config := *gamedata.GetResourcePackData(1).ResourcePackDataGen
		config.ItemsItemPrizes = gamedata.EmptyItemPrizes
		config.RadiosRadioPrizes = gamedata.EmptyRadioPrizes
		config.GroupWeightGroupWeights = weights
		config.GroupItemsItemPrizesList = []*gamedata.ItemPrizes{gamedata.EmptyItemPrizes}
		config.GroupRadiosRadioPrizesList = []*gamedata.RadioPrizes{radios}
		return &gamedata.ResourcePackData{ResourcePackDataGen: &config}
	}

	t.Run("twenty_draws_always_overflow_without_debit_or_dirty", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"2": int64(item2Start), "4": int64(item4Start)},
			"packs": bson.M{"1": int64(1)},
		})
		var events int
		m.RegisterEvent(core.EventStoragePackUpdated, func(core.Context, *life.EventArg) error { events++; return nil })
		m.RegisterEvent(core.EventStorageItemUpdated, func(core.Context, *life.EventArg) error { events++; return nil })

		do := NewStorageDomain(slog.Default())
		var opened bool
		do.OnPackOpened(func([]int64) { opened = true })
		pack := buildRadio2Pack(20)

		var (
			prizes           *gamedata.ItemPrizes
			useErr           error
			dirty, immediate bool
		)
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			ctx := c.(core.Context)
			prizes, useErr = do.UsePack(ctx, pack)
			dirty, immediate = ctx.Changes()
			return nil
		})
		require.NoError(t, err)
		require.Error(t, useErr)
		require.Nil(t, prizes)
		require.False(t, dirty)
		require.False(t, immediate)
		require.False(t, opened)
		require.Zero(t, events)
		require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, map[int64]uint64{2: item2Start, 4: item4Start}, reloadItems)
		require.Equal(t, map[int64]uint64{1: 1}, reloadPacks)
	})

	t.Run("single_draw_fits_same_starting_balances", func(t *testing.T) {
		t.Parallel()
		m, row := storageManager(t, bson.M{
			"items": bson.M{"2": int64(item2Start), "4": int64(item4Start)},
			"packs": bson.M{"1": int64(1)},
		})
		do := NewStorageDomain(slog.Default())
		var groups []int64
		do.OnPackOpened(func(indices []int64) { groups = append(groups, indices...) })
		pack := buildRadio2Pack(1)

		var (
			prizes *gamedata.ItemPrizes
			useErr error
		)
		err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
			prizes, useErr = do.UsePack(c.(core.Context), pack)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, useErr)
		require.NotNil(t, prizes)
		require.Equal(t, []int64{0}, groups)
		require.Equal(t, int64(2), row.raw.Lookup("version").Int64())

		got := prizesMap(prizes)
		wantItems := map[int64]uint64{2: item2Start + got[2], 4: item4Start + got[4]}
		reloadItems, reloadPacks := snapshotStorage(t, m)
		require.Equal(t, wantItems, reloadItems)
		require.Empty(t, reloadPacks)
	})
}
