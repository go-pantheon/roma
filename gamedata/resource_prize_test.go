package gamedata

import (
	"math"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
)

var loadPrizeCatalog = sync.OnceFunc(func() { Load("../gen/gamedata/json") })

func TestPrizesSides(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	items, err := TryNewItemPrizes(map[int64]uint64{1: 2})
	require.NoError(t, err)
	packs, err := TryNewPackPrizes(map[int64]uint64{1: 3})
	require.NoError(t, err)
	emptyItems, err := TryNewItemPrizes(map[int64]uint64{})
	require.NoError(t, err)
	require.True(t, emptyItems.IsEmpty())
	emptyPacks, err := TryNewPackPrizes(map[int64]uint64{})
	require.NoError(t, err)
	require.True(t, emptyPacks.IsEmpty())

	for _, itemSide := range []*ItemPrizes{nil, emptyItems, items} {
		for _, packSide := range []*PackPrizes{nil, emptyPacks, packs} {
			p, err := TryNewPrizes(itemSide, packSide)
			if itemSide != items && packSide != packs {
				require.ErrorIs(t, err, zerrors.ErrEmptyPrize)
				require.Nil(t, p)
				continue
			}
			require.NoError(t, err)
			require.NoError(t, p.Validate())
			var gotItems, gotPacks []uint64
			p.Walk(func(item *ItemPrize) bool {
				gotItems = append(gotItems, item.Amount())
				return true
			}, func(pack *PackPrize) bool {
				gotPacks = append(gotPacks, pack.Amount())
				return true
			})
			if itemSide == items {
				require.Equal(t, []uint64{2}, gotItems)
			} else {
				require.Empty(t, gotItems)
			}
			if packSide == packs {
				require.Equal(t, []uint64{3}, gotPacks)
			} else {
				require.Empty(t, gotPacks)
			}
			clone := p.Merge()
			require.NotSame(t, p, clone)
			require.NoError(t, clone.Validate())
			require.Len(t, clone.ItemPrizes(), len(gotItems))
			require.Len(t, clone.PackPrizes(), len(gotPacks))
		}
	}
}

func TestPrizesWalkStopsEachSideIndependently(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	items, err := TryNewItemPrizes(map[int64]uint64{1: 2, 3: 4})
	require.NoError(t, err)
	packs, err := TryNewPackPrizes(map[int64]uint64{1: 7})
	require.NoError(t, err)
	p, err := TryNewPrizes(items, packs)
	require.NoError(t, err)

	var itemCount, packCount int
	visitPack := func(pack *PackPrize) bool {
		packCount++
		require.Equal(t, uint64(7), pack.Amount())
		return true
	}
	p.Walk(func(*ItemPrize) bool {
		itemCount++
		return false
	}, visitPack)
	require.Equal(t, 1, itemCount)
	require.Equal(t, 1, packCount)

	p.Walk(nil, visitPack)
	require.Equal(t, 2, packCount)
	amounts := make(map[int64]uint64)
	p.Merge(p).Walk(func(item *ItemPrize) bool {
		amounts[item.Data().ID] = item.Amount()
		return true
	}, nil)
	require.Equal(t, map[int64]uint64{1: 4, 3: 8}, amounts)
}

func TestPrizesRejectInvalidInputs(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	var absent *Prizes
	require.ErrorIs(t, absent.Validate(), zerrors.ErrEmptyPrize)
	require.Nil(t, absent.ItemPrizes())
	require.Nil(t, absent.PackPrizes())
	absent.Walk(func(*ItemPrize) bool {
		t.Fatal("unexpected item")
		return false
	}, func(*PackPrize) bool {
		t.Fatal("unexpected pack")
		return false
	})

	item := GetResourceItemData(1)
	pack := GetResourcePackData(1)
	fakeItem, fakePack := *item, *pack
	items := NewItemPrizes(NewItemPrize(item, 2))
	packs, err := TryNewPackPrizes(map[int64]uint64{1: 3})
	require.NoError(t, err)
	valid, err := TryNewPrizes(items, packs)
	require.NoError(t, err)
	require.Nil(t, absent.Merge(valid))
	require.Nil(t, valid.Merge(nil))

	reject := func(bad *Prizes, want error) {
		t.Helper()
		require.ErrorIs(t, bad.Validate(), want)
		p, err := TryNewPrizes(bad.items, bad.packs)
		require.ErrorIs(t, err, want)
		require.Nil(t, p)
		require.Nil(t, bad.Merge(valid))
		require.Nil(t, valid.Merge(valid, bad))
		require.NoError(t, valid.Validate())
	}
	reject(&Prizes{}, zerrors.ErrEmptyPrize)
	for _, entry := range []*ItemPrize{nil, NewItemPrize(nil, 1), NewItemPrize(&ResourceItemData{}, 1), NewItemPrize(&fakeItem, 1)} {
		reject(&Prizes{items: NewItemPrizes(items.items[0], entry), packs: packs}, zerrors.ErrGameDataNotFound)
	}
	reject(&Prizes{items: NewItemPrizes(NewItemPrize(item, 0)), packs: packs}, zerrors.ErrEmptyPrize)
	withPack := func(entry *PackPrize) *Prizes {
		return &Prizes{items: items, packs: &PackPrizes{
			packs: map[int64]*PackPrize{1: entry}, packList: []*PackPrize{entry},
		}}
	}
	for _, entry := range []*PackPrize{nil, NewPackPrize(nil, 1), NewPackPrize(&ResourcePackData{}, 1), NewPackPrize(&fakePack, 1)} {
		reject(withPack(entry), zerrors.ErrGameDataNotFound)
	}
	reject(withPack(NewPackPrize(pack, 0)), zerrors.ErrEmptyPrize)
	reject(&Prizes{items: items, packs: &PackPrizes{packs: packs.packs}}, zerrors.ErrGameDataNotFound)
	require.Equal(t, uint64(2), valid.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(3), valid.PackPrizes()[0].Amount())
}

func TestPrizesMergeAndClone(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()
	item := GetResourceItemData(1)
	items := NewItemPrizes(NewItemPrize(item, 2), NewItemPrize(item, 3))
	packs, err := TryNewPackPrizes(map[int64]uint64{1: 7})
	require.NoError(t, err)
	left, err := TryNewPrizes(items, nil)
	require.NoError(t, err)
	right, err := TryNewPrizes(nil, packs)
	require.NoError(t, err)

	merged := left.Merge(right, left, right)
	require.NoError(t, merged.Validate())
	require.Len(t, merged.ItemPrizes(), 1)
	require.Len(t, merged.PackPrizes(), 1)
	require.Equal(t, uint64(10), merged.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(14), merged.PackPrizes()[0].Amount())
	require.Equal(t, uint64(5), items.CloneWith().Items()[0].Amount())
	cloned := packs.CloneWith(packs)
	require.True(t, IsPackPrizesValid(cloned))
	require.Same(t, cloned.packs[1], cloned.packList[0])
	require.Equal(t, uint64(14), cloned.Packs()[0].Amount())

	hugeItems, err := TryNewItemPrizes(map[int64]uint64{1: math.MaxUint64 - 1})
	require.NoError(t, err)
	hugePacks, err := TryNewPackPrizes(map[int64]uint64{1: math.MaxUint64 - 1})
	require.NoError(t, err)
	huge, err := TryNewPrizes(hugeItems, hugePacks)
	require.NoError(t, err)
	total := merged.Merge(huge)
	require.Equal(t, uint64(math.MaxUint64), total.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(math.MaxUint64), total.PackPrizes()[0].Amount())
	require.Equal(t, uint64(math.MaxUint64-1), huge.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(math.MaxUint64-1), huge.PackPrizes()[0].Amount())

	gotItems, gotPacks := merged.ItemPrizes(), merged.PackPrizes()
	*gotItems[0], *gotPacks[0] = ItemPrize{}, PackPrize{}
	gotItems[0], gotPacks[0] = nil, nil
	require.NoError(t, merged.Validate())
	require.Equal(t, uint64(10), merged.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(14), merged.PackPrizes()[0].Amount())
	require.Len(t, left.ItemPrizes(), 2)
	require.Equal(t, uint64(2), left.ItemPrizes()[0].Amount())
	require.Equal(t, uint64(3), left.ItemPrizes()[1].Amount())
	require.Empty(t, left.PackPrizes())
	require.Empty(t, right.ItemPrizes())
	require.Equal(t, uint64(7), right.PackPrizes()[0].Amount())
}
