package domain

import (
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAddPrizesRejectBeforeRecover(t *testing.T) {
	t.Parallel()
	loadCatalog()
	valid := capPrizes(t, 1)
	empty := new(gamedata.Prizes)
	do := NewStorageDomain(slogDiscard())
	require.ErrorIs(t, do.CanAddPrizes(), zerrors.ErrEmptyPrize)
	require.ErrorIs(t, do.CanAddPrizes(valid, nil), zerrors.ErrEmptyPrize)
	require.ErrorIs(t, do.CanAddPrizes(valid, empty), zerrors.ErrEmptyPrize)

	for _, tc := range []struct {
		name string
		opts []WithAddArg
	}{
		{"empty", []WithAddArg{WithPrizes()}},
		{"nil", []WithAddArg{WithPrizes(nil)}},
		{"empty_after_valid", []WithAddArg{WithPrizes(valid), WithPrizes()}},
		{"empty_before_valid", []WithAddArg{WithPrizes(), WithPrizes(valid)}},
		{"nil_before_valid", []WithAddArg{WithPrizes(nil), WithPrizes(valid)}},
		{"invalid_before_valid", []WithAddArg{WithPrizes(empty), WithPrizes(valid)}},
		{"invalid_tail", []WithAddArg{WithPrizes(valid, empty)}},
		{"nil_with_parts", []WithAddArg{WithItems(valid.ItemPrizes()...), WithPacks(valid.PackPrizes()...), WithPrizes(valid, nil)}},
		{"invalid_item", []WithAddArg{WithPrizes(valid), WithItems(gamedata.NewItemPrize(gamedata.GetResourceItemData(1), 0))}},
		{"invalid_pack", []WithAddArg{WithPrizes(valid), WithPacks(gamedata.NewPackPrize(gamedata.GetResourcePackData(1), 0))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := time.Unix(1_700_000_000, 0)
			m, row := storageManager(t, bson.M{
				"items":          bson.M{"3": int64(10)},
				"packs":          bson.M{"1": int64(2)},
				"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": base.Unix()}},
			})
			reply := new(recordingResponder)
			var addErr error
			var dirty, immediate bool
			var balance *climsg.UserStorageProto
			err := m.Execute(t.Context(), 17, reply, func(c life.Context) error {
				ctx := fixedNowContext{Context: c.(core.Context), now: base.Add(time.Minute)}
				addErr = do.Add(ctx, tc.opts...)
				dirty, immediate = ctx.Changes()
				balance = ctx.User().Storage().EncodeClient()
				return nil
			})
			require.NoError(t, err)
			require.ErrorIs(t, addErr, zerrors.ErrEmptyPrize)
			require.False(t, dirty)
			require.False(t, immediate)
			require.Equal(t, map[int64]uint64{3: 10}, balance.Items)
			require.Equal(t, map[int64]uint64{1: 2}, balance.Packs)
			require.Len(t, balance.RecoveryInfos, 1)
			require.Equal(t, base.Unix(), balance.RecoveryInfos[3].UpdatedAt)
			require.Empty(t, reply.snapshot())
			require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
		})
	}
}

func TestAddWithoutPrizesStillRecovers(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0)
	m, _ := storageManager(t, bson.M{
		"items":          bson.M{"3": int64(10)},
		"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": base.Unix()}},
	})
	do := NewStorageDomain(slogDiscard())
	var addErr error
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := fixedNowContext{Context: c.(core.Context), now: base.Add(time.Minute)}
		addErr = do.Add(ctx, WithItems(nil))
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, addErr, zerrors.ErrGameDataNotFound)
	items, _ := snapshotStorage(t, m)
	require.Equal(t, map[int64]uint64{3: 16}, items)
}

func TestAddPrizesSingleSides(t *testing.T) {
	t.Parallel()
	loadCatalog()
	items, err := gamedata.TryNewItemPrizes(map[int64]uint64{1: 3})
	require.NoError(t, err)
	packs, err := gamedata.TryNewPackPrizes(map[int64]uint64{1: 2})
	require.NoError(t, err)
	item, err := gamedata.TryNewPrizes(items, nil)
	require.NoError(t, err)
	pack, err := gamedata.TryNewPrizes(nil, packs)
	require.NoError(t, err)

	for _, tc := range []struct {
		name         string
		opts         []WithAddArg
		items, packs map[int64]uint64
	}{
		{"items", []WithAddArg{WithPrizes(item)}, map[int64]uint64{1: 3}, map[int64]uint64{}},
		{"packs", []WithAddArg{WithPrizes(pack)}, map[int64]uint64{}, map[int64]uint64{1: 2}},
		{"both", []WithAddArg{WithPrizes(item, pack)}, map[int64]uint64{1: 3}, map[int64]uint64{1: 2}},
		{"repeated", []WithAddArg{WithPrizes(pack), WithPrizes(item, pack)}, map[int64]uint64{1: 3}, map[int64]uint64{1: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := storageManager(t, bson.M{})
			do := NewStorageDomain(slogDiscard())
			reply := new(recordingResponder)
			err := m.Execute(t.Context(), 17, reply, func(c life.Context) error {
				return do.Add(c.(core.Context), tc.opts...)
			})
			require.NoError(t, err)
			pushes := reply.snapshot()
			require.Len(t, pushes, 1)
			msg := pushes[0].msg.(*climsg.SCPushItemUpdated)
			require.Equal(t, tc.items, msg.Items)
			require.Equal(t, tc.packs, msg.Packs)
			gotItems, gotPacks := snapshotStorage(t, m)
			require.Equal(t, tc.items, gotItems)
			require.Equal(t, tc.packs, gotPacks)
		})
	}
}
