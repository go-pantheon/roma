package gamedata

import (
	"math"
	"testing"

	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
)

func TestPackCatalogPositions(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	pack := GetResourcePackData(1)
	require.Len(t, pack.GroupItemsItemPrizesList, 3)
	require.Len(t, pack.GroupRadiosRadioPrizesList, 3)
	require.True(t, pack.GroupItemsItemPrizesList[2].IsEmpty())
	require.True(t, pack.GroupRadiosRadioPrizesList[0].IsEmpty())
	require.True(t, pack.GroupRadiosRadioPrizesList[1].IsEmpty())
	tables := pack.GroupRadiosRadioPrizesList[2].Radios()
	require.Len(t, tables, 1)
	require.Equal(t, int64(1), tables[0].Data().Id())
	require.Equal(t, uint64(20), tables[0].Amount())

	// Hold nested table positions at zero to isolate the outer group.
	for _, tc := range []struct {
		position uint64
		group    int64
		want     map[int64]uint64
	}{
		{1, 0, map[int64]uint64{1: 10100, 2: 400, 5: 2}},
		{9, 0, map[int64]uint64{1: 10100, 2: 400, 5: 2}},
		{10, 1, map[int64]uint64{1: 100, 2: 10400, 5: 1}},
		{15, 1, map[int64]uint64{1: 100, 2: 10400, 5: 1}},
		{19, 1, map[int64]uint64{1: 100, 2: 10400, 5: 1}},
		{20, 2, map[int64]uint64{1: 100, 2: 2400, 5: 1}},
		{30, 2, map[int64]uint64{1: 100, 2: 2400, 5: 1}},
		{999, 2, map[int64]uint64{1: 100, 2: 2400, 5: 1}},
	} {
		prizes, group, err := pack.draw(func(w *GroupWeights) int64 {
			var pos uint64
			if w == pack.GroupWeightGroupWeights {
				pos = tc.position
			}
			idx, ok := w.Value(pos)
			require.True(t, ok)
			return idx
		})
		require.NoError(t, err)
		require.Equal(t, tc.group, group, "position %d", tc.position)
		got := make(map[int64]uint64)
		for _, item := range prizes.Items() {
			got[item.Data().ID] = item.Amount()
		}
		require.Equal(t, tc.want, got, "position %d", tc.position)
	}
	_, ok := pack.GroupWeightGroupWeights.Value(1000)
	require.False(t, ok)
}

func TestPackIndependentRadioDraws(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	pack := GetResourcePackData(1)
	var fixed, mixed int
	selected := false
	prizes, group, err := pack.draw(func(w *GroupWeights) int64 {
		if w == pack.GroupWeightGroupWeights {
			selected = true
			return 2
		}
		if !selected {
			fixed++
			return 0
		}
		require.Same(t, GetResourceRadioData(1).GroupWeightsGroupWeights, w)
		mixed++
		return int64((mixed - 1) % 3)
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), group)
	require.Equal(t, 2, fixed)
	require.Equal(t, 20, mixed)
	got := make(map[int64]uint64)
	for _, item := range prizes.Items() {
		got[item.Data().ID] = item.Amount()
	}
	// The twenty draws yield seven currency, seven item 4 and six item 5 rewards.
	require.Equal(t, map[int64]uint64{1: 100, 2: 1100, 4: 70, 5: 7}, got)
}

func TestPackRadioBudget(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	config := *GetResourcePackData(1).ResourcePackDataGen
	pack := &ResourcePackData{&config}
	radios := func(amount uint64) *RadioPrizes {
		t.Helper()
		rs, err := TryNewRadioPrizes(map[int64]uint64{1: amount})
		require.NoError(t, err)
		return rs
	}
	// Two fixed draws leave each mutually exclusive group its own 98 draws.
	config.GroupRadiosRadioPrizesList = []*RadioPrizes{radios(98), EmptyRadioPrizes, radios(98)}
	calls := 0
	_, _, err := pack.draw(func(*GroupWeights) int64 { calls++; return 0 })
	require.NoError(t, err)
	require.Equal(t, 101, calls) // includes one outer group selection
	for _, amount := range []uint64{99, math.MaxUint64} {
		config.GroupRadiosRadioPrizesList[2] = radios(amount)
		prizes, group, err := pack.draw(func(*GroupWeights) int64 {
			t.Fatal("sampled before checking all possible groups")
			return 0
		})
		require.Error(t, err)
		require.Nil(t, prizes)
		require.Equal(t, int64(-1), group)
	}
}

func TestRadioRandBudget(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	for _, amount := range []uint64{99, 100, math.MaxUint64} {
		rs, err := TryNewRadioPrizes(map[int64]uint64{1: amount, 2: 1})
		require.NoError(t, err)
		if amount == 99 {
			require.NotNil(t, rs.Rand())
		} else {
			require.Nil(t, rs.Rand())
		}
	}
}

func TestPackGroupInputs(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	items, err := TryNewItemPrizesList([]map[int64]uint64{nil, {1: 1}, {}})
	require.NoError(t, err)
	require.Len(t, items, 3)
	require.True(t, items[0].IsEmpty())
	require.False(t, items[1].IsEmpty())
	require.True(t, items[2].IsEmpty())
}

func TestPackRejectsInvalidGroups(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	_, err := TryNewItemPrizesList([]map[int64]uint64{{1: 1}, {2: 0}})
	require.ErrorIs(t, err, zerrors.ErrEmptyPrize)
	_, err = TryNewRadioPrizesList([]map[int64]uint64{{1: 1}, {2: 0}})
	require.ErrorIs(t, err, zerrors.ErrEmptyPrize)
}

func TestPackWeights(t *testing.T) {
	t.Parallel()
	for _, values := range [][]uint64{nil, {0, 0}, {math.MaxUint64, 1}} {
		_, err := TryNewGroupWeights(values)
		require.Error(t, err, "weights %v", values)
	}
	w, err := TryNewGroupWeights([]uint64{0, 1})
	require.NoError(t, err)
	require.Equal(t, int64(1), w.Rand())
}

func TestPackRandRejectsPartialRewards(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	config := *GetResourcePackData(1).ResourcePackDataGen
	pack := &ResourcePackData{&config}
	config.GroupRadiosRadioPrizesList = config.GroupRadiosRadioPrizesList[:1]
	require.Nil(t, pack.Rand())

	config = *GetResourcePackData(1).ResourcePackDataGen
	config.GroupItemsItemPrizesList = config.GroupItemsItemPrizesList[:2]
	require.Nil(t, pack.Rand())
	config = *GetResourcePackData(1).ResourcePackDataGen
	config.GroupWeightGroupWeights = nil
	require.Nil(t, pack.Rand())

	config = *GetResourcePackData(1).ResourcePackDataGen
	prizes, group, err := pack.draw(func(*GroupWeights) int64 { return -1 })
	require.Error(t, err)
	require.Nil(t, prizes)
	require.Equal(t, int64(-1), group)
}

func TestPackRandRejectsOverflow(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	weights, err := TryNewGroupWeights([]uint64{1})
	require.NoError(t, err)
	pack := &ResourcePackData{&ResourcePackDataGen{
		ItemsItemPrizes:            NewItemPrizes(NewItemPrize(GetResourceItemData(3), 100)),
		RadiosRadioPrizes:          EmptyRadioPrizes,
		GroupWeightGroupWeights:    weights,
		GroupItemsItemPrizesList:   []*ItemPrizes{NewItemPrizes(NewItemPrize(GetResourceItemData(3), 1))},
		GroupRadiosRadioPrizesList: []*RadioPrizes{EmptyRadioPrizes},
	}}
	require.Nil(t, pack.Rand())
	pack.ItemsItemPrizes = NewItemPrizes(NewItemPrize(GetResourceItemData(3), 99))
	prizes, group, err := pack.Draw()
	require.NoError(t, err)
	require.Zero(t, group)
	require.Equal(t, uint64(100), prizes.Items()[0].Amount())
	require.Equal(t, uint64(99), pack.ItemsItemPrizes.Items()[0].Amount())
	pack.ItemsItemPrizes = NewItemPrizes(NewItemPrize(GetResourceItemData(3), math.MaxUint64))
	require.Nil(t, pack.Rand())
}

func TestDrawFixedPack(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	w, err := TryNewGroupWeights([]uint64{1})
	require.NoError(t, err)
	pack := &ResourcePackData{&ResourcePackDataGen{
		PackDataBaseGen:         GetResourcePackData(1).PackDataBaseGen,
		ItemsItemPrizes:         NewItemPrizes(NewItemPrize(GetResourceItemData(1), 7)),
		RadiosRadioPrizes:       EmptyRadioPrizes,
		GroupWeightGroupWeights: w,
	}}
	prizes, group, err := pack.Draw()
	require.NoError(t, err)
	require.Equal(t, int64(-1), group)
	require.Equal(t, pack.ItemsItemPrizes.Items(), prizes.Items())
	pack.GroupItemsItemPrizesList = []*ItemPrizes{EmptyItemPrizes}
	pack.GroupRadiosRadioPrizesList = []*RadioPrizes{EmptyRadioPrizes}
	require.Equal(t, prizes.Items(), pack.Rand().Items())
	_, _, err = pack.draw(func(*GroupWeights) int64 { return 1 })
	require.Error(t, err)
	pack.ItemsItemPrizes = EmptyItemPrizes
	_, _, err = pack.Draw()
	require.ErrorIs(t, err, zerrors.ErrEmptyPrize)
	pack.ItemsItemPrizes = NewItemPrizes(NewItemPrize(nil, 1))
	_, _, err = pack.Draw()
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
}

func TestDrawRejectsInvalidNestedTableBeforeSelection(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	config := *GetResourcePackData(1).ResourcePackDataGen
	pack := &ResourcePackData{&config}
	table := *GetResourceRadioData(1).ResourceRadioDataGen
	table.GroupItemsItemPrizesList = table.GroupItemsItemPrizesList[:2]
	entry := NewRadioPrize(&ResourceRadioData{&table}, 1)
	bad := &RadioPrizes{radios: map[int64]*RadioPrize{1: entry}, radioList: []*RadioPrize{entry}}
	config.GroupRadiosRadioPrizesList = []*RadioPrizes{EmptyRadioPrizes, EmptyRadioPrizes, bad}
	prizes, group, err := pack.draw(func(*GroupWeights) int64 {
		t.Fatal("selected before checking table lengths")
		return 0
	})
	require.Error(t, err)
	require.Nil(t, prizes)
	require.Equal(t, int64(-1), group)
	require.Nil(t, bad.Rand())
}
