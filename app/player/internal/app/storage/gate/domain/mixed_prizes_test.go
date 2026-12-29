package domain

import (
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMixedBatchRequiresCatalogEntries(t *testing.T) {
	t.Parallel()
	loadCatalog()
	valid := capPrizes(t, 1)
	item := *gamedata.GetResourceItemData(1)
	pack := *gamedata.GetResourcePackData(1)
	foreign := item
	generated := *item.ResourceItemDataGen
	baseData := *generated.ItemDataBaseGen
	baseData.ID = 999999
	generated.ItemDataBaseGen = &baseData
	foreign.ResourceItemDataGen = &generated
	badItem := WithItems(gamedata.NewItemPrize(&item, 5))
	badPack := WithPacks(gamedata.NewPackPrize(&pack, 5))
	for name, opts := range map[string][]WithAddArg{
		"unknown id":    {WithPrizes(valid), WithItems(gamedata.NewItemPrize(&foreign, 5))},
		"item":          {WithPrizes(valid), badItem},
		"pack":          {badPack, WithPrizes(valid)},
		"broken item":   {WithItems(gamedata.NewItemPrize(&gamedata.ResourceItemData{}, 5)), WithPrizes(valid)},
		"broken pack":   {WithPrizes(valid), WithPacks(gamedata.NewPackPrize(&gamedata.ResourcePackData{}, 5))},
		"replaced item": {badItem, WithItems(valid.ItemPrizes()...), WithPrizes(valid)},
		"replaced pack": {WithPrizes(valid), badPack, WithPacks(valid.PackPrizes()...)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := time.Unix(1700000000, 0)
			m, row := storageManager(t, bson.M{"items": bson.M{"3": int64(10)}, "recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": base.Unix()}}})
			sender := new(recordingResponder)
			var result error
			var changed, immediate bool
			err := m.Execute(t.Context(), 17, sender, func(c life.Context) error {
				ctx := fixedNowContext{Context: c.(core.Context), now: base.Add(time.Minute)}
				result = NewStorageDomain(slogDiscard()).Add(ctx, opts...)
				changed, immediate = ctx.Changes()
				return nil
			})
			require.NoError(t, err)
			require.ErrorIs(t, result, zerrors.ErrGameDataNotFound)
			require.False(t, changed || immediate)
			require.Empty(t, sender.snapshot())
			require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
			items, packs := snapshotStorage(t, m)
			require.Equal(t, map[int64]uint64{3: 10}, items)
			require.Empty(t, packs)
		})
	}
}
