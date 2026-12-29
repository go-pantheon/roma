package domain

import (
	"math"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAddCapBoundaries(t *testing.T) {
	t.Parallel()
	loadCatalog()
	item := gamedata.GetResourceItemData(3)
	pack := gamedata.GetResourcePackData(1)
	for _, tc := range []struct {
		name               string
		first, extra, want uint64
	}{
		{"zero", 0, 0, 0},
		{"below", 98, 1, 99},
		{"exact", 99, 1, 100},
		{"first_over", 101, 0, 100},
		{"first_extreme", math.MaxUint64, 0, 100},
		{"append_extreme", 1, math.MaxUint64, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := object.NewStorage().(*object.Storage)
			if tc.first == 0 {
				require.ErrorIs(t, st.AddItem(item, 0), zerrors.ErrEmptyPrize)
				require.ErrorIs(t, st.AddPack(pack, 0), zerrors.ErrEmptyPrize)
				require.Empty(t, st.Items)
				require.Empty(t, st.Packs)
				require.Empty(t, st.RecoveryInfos)
				return
			}
			require.NoError(t, st.AddItem(item, tc.first))
			require.NoError(t, st.AddPack(pack, tc.first))
			timer := st.RecoveryInfos[3]
			require.NotNil(t, timer)
			if tc.extra != 0 {
				require.NoError(t, st.AddItem(item, tc.extra))
				require.NoError(t, st.AddPack(pack, tc.extra))
			}
			require.Same(t, timer, st.RecoveryInfos[3])
			require.Equal(t, tc.want, st.Items[3].Amount())
			require.Equal(t, tc.want, st.Packs[1].Amount())
		})
	}
}

func capPrizes(t *testing.T, amount uint64) *gamedata.Prizes {
	t.Helper()
	items, err := gamedata.TryNewItemPrizes(map[int64]uint64{1: amount, 3: amount})
	require.NoError(t, err)
	packs, err := gamedata.TryNewPackPrizes(map[int64]uint64{1: amount})
	require.NoError(t, err)
	prizes, err := gamedata.TryNewPrizes(items, packs)
	require.NoError(t, err)
	return prizes
}

func TestAddCapMergedDeltas(t *testing.T) {
	t.Parallel()
	m, _ := storageManager(t, bson.M{
		"items": bson.M{"3": int64(98)}, "packs": bson.M{"1": int64(99)},
	})
	do := NewStorageDomain(slogDiscard())
	one, huge := capPrizes(t, 1), capPrizes(t, math.MaxUint64)
	items, packs := map[int64]uint64{}, map[int64]uint64{}
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := c.(core.Context)
		up, err := do.addPrizes(ctx, one, huge, huge)
		if err != nil {
			return err
		}
		up.WalkItem(func(d *gamedata.ResourceItemData, amount uint64) { items[d.Id()] = amount })
		up.WalkPack(func(d *gamedata.ResourcePackData, amount uint64) { packs[d.Id()] = amount })
		do.AfterUpdate(ctx, up, 0, false)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, map[int64]uint64{1: math.MaxInt64, 3: 2}, items)
	require.Equal(t, map[int64]uint64{1: 1}, packs)
	items, packs = snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{1: math.MaxInt64, 3: 100}, items)
	require.Equal(t, map[int64]uint64{1: 100}, packs)
}

func TestAddCapNotifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		steak, pack int64
		recoverDue  bool
	}{
		{"full", 100, 100, false},
		{"legacy_over", 101, 102, false},
		{"only_item", 99, 102, false},
		{"only_pack", 101, 99, false},
		{"timer_only", 100, 100, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkCapNotifications(t, tc.steak, tc.pack, tc.recoverDue)
		})
	}
}

func checkCapNotifications(t *testing.T, steak, pack int64, recoverDue bool) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0)
	initial := bson.M{
		"items": bson.M{"1": int64(math.MaxInt64), "3": steak},
		"packs": bson.M{"1": pack},
	}
	if recoverDue {
		initial["recovery_infos"] = bson.M{"3": bson.M{"data_id": int64(3), "updated_at": now.Add(-time.Minute).Unix()}}
	}
	m, row := storageManager(t, initial)
	do := NewStorageDomain(slogDiscard())
	var added, itemIDs, packIDs []int64
	do.OnItemsAdded(func(_ core.Context, ids []int64) func() {
		added = append(added, ids...)
		return nil
	})
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		itemIDs = append(itemIDs, life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs)...)
		return nil
	})
	m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, arg *life.EventArg) error {
		packIDs = append(packIDs, life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs)...)
		return nil
	})
	prizes := capPrizes(t, math.MaxUint64)
	reply := new(recordingResponder)
	var dirty, immediate bool
	err := m.Execute(t.Context(), 17, reply, func(c life.Context) error {
		ctx := fixedNowContext{Context: c.(core.Context), now: now}
		err := do.Add(ctx, WithPrizes(prizes))
		dirty, immediate = ctx.Changes()
		return err
	})
	require.NoError(t, err)
	changed := steak < 100 || pack < 100
	require.Equal(t, changed || recoverDue, dirty)
	require.False(t, immediate)
	wantVersion := int64(1)
	if changed || recoverDue {
		wantVersion++
	}
	require.Equal(t, wantVersion, row.raw.Lookup("version").Int64())
	if recoverDue {
		require.Equal(t, now.Unix(), row.raw.Lookup("modules", "storage", "storage", "recovery_infos", "3", "updated_at").Int64())
	}
	items, packs := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{1: math.MaxInt64, 3: uint64(max(100, steak))}, items)
	require.Equal(t, map[int64]uint64{1: uint64(max(100, pack))}, packs)
	require.Equal(t, added, itemIDs)
	if !changed {
		require.Empty(t, added)
		require.Empty(t, packIDs)
		require.Empty(t, reply.snapshot())
		return
	}
	pushes := reply.snapshot()
	require.Len(t, pushes, 1)
	msg := pushes[0].msg.(*climsg.SCPushItemUpdated)
	if steak < 100 {
		require.Equal(t, []int64{3}, added)
		require.Empty(t, packIDs)
		require.Equal(t, map[int64]uint64{3: 100}, msg.Items)
		require.Empty(t, msg.Packs)
	} else {
		require.Empty(t, added)
		require.Equal(t, []int64{1}, packIDs)
		require.Empty(t, msg.Items)
		require.Equal(t, map[int64]uint64{1: 100}, msg.Packs)
	}
}

func TestAddCapFirstGrantAndFullRetry(t *testing.T) {
	t.Parallel()
	m, row := storageManager(t, bson.M{})
	do := NewStorageDomain(slogDiscard())
	item, err := gamedata.TryNewItemPrize(1, math.MaxUint64)
	require.NoError(t, err)
	pack, err := gamedata.TryNewPackPrize(1, math.MaxUint64)
	require.NoError(t, err)
	reply := new(recordingResponder)
	for range 2 {
		err := m.Execute(t.Context(), 17, reply, func(c life.Context) error {
			return do.Add(c.(core.Context), WithItems(item), WithPacks(pack))
		})
		require.NoError(t, err)
		require.EqualValues(t, 2, row.raw.Lookup("version").Int64())
	}
	items, packs := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{1: math.MaxInt64}, items)
	require.Equal(t, map[int64]uint64{1: 100}, packs)
	pushes := reply.snapshot()
	require.Len(t, pushes, 1)
	msg := pushes[0].msg.(*climsg.SCPushItemUpdated)
	require.Equal(t, items, msg.Items)
	require.Equal(t, packs, msg.Packs)
}
