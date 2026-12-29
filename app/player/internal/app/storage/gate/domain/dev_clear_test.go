package domain

import (
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestClearStorageAndReload(t *testing.T) {
	t.Parallel()
	m, row := storageManager(t, bson.M{
		"items":          bson.M{"1": int64(7), "3": int64(0)},
		"packs":          bson.M{"1": int64(5)},
		"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": int64(1000)}},
	})
	do := NewStorageDomain(slogDiscard())
	do.OnItemsAdded(func(core.Context, []int64) func() {
		t.Error("clear triggered the item addition hook")
		return nil
	})
	var itemEvents []itemEventRecord
	var packEvents [][]int64
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, arg *life.EventArg) error {
		itemEvents = append(itemEvents, itemEventRecord{
			ids:      life.GetArg[[]int64](arg, core.ArgKeyStorageItemIDs),
			balances: life.GetArg[[]uint64](arg, core.ArgKeyStorageItemBalances),
		})
		return nil
	})
	m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, arg *life.EventArg) error {
		packEvents = append(packEvents, life.GetArg[[]int64](arg, core.ArgKeyStoragePackIDs))
		return nil
	})

	responder := new(recordingResponder)
	err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
		return do.Clear(c.(core.Context))
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())

	err = m.Execute(t.Context(), 17, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		st := ctx.User().Storage()
		assert.Empty(t, st.Items)
		assert.Empty(t, st.Packs)
		assert.Empty(t, st.RecoveryInfos)
		if err := do.Clear(ctx); err != nil {
			return err
		}
		dirty, _ := ctx.Changes()
		assert.False(t, dirty)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), row.token.Epoch)
	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	require.Equal(t, []itemEventRecord{{ids: []int64{1, 3}, balances: []uint64{0, 0}}}, itemEvents)
	require.Equal(t, [][]int64{{1}}, packEvents)
	pushes := responder.snapshot()
	require.Len(t, pushes, 1)
	msg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Equal(t, map[int64]uint64{1: 0, 3: 0}, msg.Items)
	require.Equal(t, map[int64]uint64{1: 0}, msg.Packs)
}

func TestClearStorageSparseEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		seed func(*object.Storage)
	}{
		{"recovery_only", func(st *object.Storage) {
			st.RecoveryInfos[3] = &object.RecoveryInfo{Id: 3}
		}},
		{"missing_data", func(st *object.Storage) {
			st.Items[1], st.Items[2] = nil, object.NewItemInfo(nil, 7)
			st.Packs[1], st.Packs[2] = nil, object.NewPackInfo(nil, 5)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, row := storageManager(t, bson.M{})
			do := NewStorageDomain(slogDiscard())
			responder := new(recordingResponder)
			err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
				ctx := c.(core.Context)
				st := ctx.User().Storage()
				tc.seed(st)
				if err := do.Clear(ctx); err != nil {
					return err
				}
				dirty, _ := ctx.Changes()
				assert.True(t, dirty)
				assert.Empty(t, st.Items)
				assert.Empty(t, st.Packs)
				assert.Empty(t, st.RecoveryInfos)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
			require.Empty(t, responder.snapshot())
		})
	}
}

func TestClearStorageZeroPack(t *testing.T) {
	t.Parallel()
	m, _ := storageManager(t, bson.M{})
	do := NewStorageDomain(slogDiscard())
	responder := new(recordingResponder)
	err := m.Execute(t.Context(), 17, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		ctx.User().Storage().Packs[1] = object.NewPackInfo(gamedata.GetResourcePackData(1), 0)
		return do.Clear(ctx)
	})
	require.NoError(t, err)
	pushes := responder.snapshot()
	require.Len(t, pushes, 1)
	msg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Empty(t, msg.Items)
	require.Equal(t, map[int64]uint64{1: 0}, msg.Packs)
}
