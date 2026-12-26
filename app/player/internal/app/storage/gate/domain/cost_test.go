package domain

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userdomain "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var loadCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../../../../gen/gamedata/json") })

type storageNode struct{ retired atomic.Bool }

func (*storageNode) BootID() string                                { return "storage" }
func (n *storageNode) Valid() bool                                 { return !n.retired.Load() }
func (n *storageNode) Retire()                                     { n.retired.Store(true) }
func (n *storageNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

// Store only BSON between worker lifetimes, so no in-memory item can survive a reload.
type playerRow struct {
	raw   bson.Raw
	token ownership.Token
}

func (r *playerRow) Acquire(_ context.Context, _ int64, _ bson.M) (ownership.Token, bson.Raw, error) {
	r.token.Epoch++
	r.token.BootID = "storage"
	r.token.ActivationID = "active"
	return r.token, r.raw, nil
}

func (r *playerRow) Valid(token ownership.Token) bool { return r.token == token && token.BootID != "" }

func (r *playerRow) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	if !r.Valid(token) || r.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	doc := bson.M{"id": id, "version": version + 1}
	maps.Copy(doc, set)
	raw, err := bson.Marshal(doc)
	if err == nil {
		r.raw = raw
	}
	return err
}

func (r *playerRow) Release(_ context.Context, _ int64, token ownership.Token, version int64) error {
	if !r.Valid(token) || r.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	r.token.BootID = ""
	return nil
}

func storageManager(t *testing.T, storage bson.M) (*core.Manager, *playerRow) {
	t.Helper()
	loadCatalog()
	doc, err := core.EncodePlayerSnapshot(userobj.NewUser(17), new(dbv1.UserProto))
	require.NoError(t, err)
	doc["id"], doc["sid"], doc["version"] = int64(17), int64(5), int64(1)
	fields := bson.M{"items": bson.M{}, "packs": bson.M{}, "recovery_infos": bson.M{}}
	maps.Copy(fields, storage)
	doc["modules"].(bson.M)["storage"] = bson.M{"storage": fields}
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)
	row := &playerRow{raw: raw}
	m, stop := core.NewManager(slog.Default(), &storageNode{}, userdomain.NewUserDomain(row), nil)
	t.Cleanup(stop)
	return m, row
}

func TestCostToZeroCheckpointAndReload(t *testing.T) {
	t.Parallel()
	m, row := storageManager(t, bson.M{})
	do := NewStorageDomain(slog.Default())
	costs, err := gamedata.TryNewCosts(map[int64]uint64{1: 5, 3: 5, 4: 5})
	require.NoError(t, err)
	err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := c.(core.Context)
		for _, id := range []int64{1, 2, 3, 4} {
			if err := ctx.User().Storage().AddItem(gamedata.GetResourceItemData(id), 5); err != nil {
				return err
			}
		}
		return do.Cost(ctx, costs)
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	items := row.raw.Lookup("modules", "storage", "storage", "items").Document()
	for _, id := range []string{"1", "3", "4"} {
		require.Zero(t, items.Lookup(id).Int64())
	}
	var balances map[int64]uint64
	var recovering bool
	err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		storage := c.(core.Context).User().Storage()
		balances = storage.EncodeClient().Items
		recovering = storage.RecoveryInfos[3] != nil
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), row.token.Epoch)
	require.Equal(t, map[int64]uint64{1: 0, 2: 5, 3: 0, 4: 0}, balances)
	require.True(t, recovering)
	_, err = gamedata.TryNewItemPrize(1, 0)
	require.ErrorIs(t, err, zerrors.ErrEmptyPrize)
}

func TestStoredIntegerBalances(t *testing.T) {
	t.Parallel()
	m, row := storageManager(t, bson.M{"items": bson.M{"1": int32(0), "2": int64(0), "4": int32(7)}})
	var balances map[int64]uint64
	err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		balances = c.(core.Context).User().Storage().EncodeClient().Items
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, map[int64]uint64{1: 0, 2: 0, 4: 7}, balances)
	require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
}

func TestRejectInvalidStorage(t *testing.T) {
	t.Parallel()
	for name, storage := range map[string]bson.M{
		"fractional":       {"items": bson.M{"1": 1.5}},
		"negative":         {"items": bson.M{"1": int64(-1)}},
		"unknown zero":     {"items": bson.M{"999999": int64(0)}},
		"unknown positive": {"items": bson.M{"999999": int64(1)}},
		"zero pack":        {"packs": bson.M{"1": int64(0)}},
		"null":             {"items": bson.M{"1": nil}},
		"boolean":          {"items": bson.M{"1": false}},
		"boolean true":     {"items": bson.M{"1": true}},
		"case alias":       {"Items": bson.M{"1": false}},
		"string":           {"items": bson.M{"1": "0"}},
		"missing item":     {"recovery_infos": bson.M{"3": bson.M{"data_id": int64(3)}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, row := storageManager(t, storage)
			err := m.ExecuteEvent(t.Context(), 17, func(life.Context) error { return nil })
			require.Error(t, err)
			require.Empty(t, row.token.BootID)
			require.Equal(t, int64(1), row.raw.Lookup("version").Int64())
		})
	}
}

func BenchmarkStorageRestore(b *testing.B) {
	loadCatalog()
	p := &dbv1.UserStorageProto{Items: map[int64]uint64{1: 0, 2: 5, 3: 0, 4: 0}, RecoveryInfos: map[int64]*dbv1.ItemRecoveryInfoProto{3: {DataId: 3, UpdatedAt: 1700000000}}}
	raw, err := bson.Marshal(p)
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		var decoded dbv1.UserStorageProto
		if err := bson.Unmarshal(raw, &decoded); err != nil {
			b.Fatal(err)
		}
		if err := object.ValidateItemBalances(bson.Raw(raw).Lookup("items"), decoded.Items); err != nil {
			b.Fatal(err)
		}
		if err := object.NewStorage().DecodeServer(&decoded); err != nil {
			b.Fatal(err)
		}
	}
}

func TestItemBalanceBSON(t *testing.T) {
	t.Parallel()
	raw, err := bson.Marshal(bson.M{
		"balances": bson.M{"1": int32(0), "2": int64(0), "3": int64(50)},
		"negative": bson.M{"1": int64(-1)},
		"null":     bson.M{"1": nil},
		"false":    bson.M{"1": false},
		"true":     bson.M{"1": true},
		"string":   bson.M{"1": "0"},
		"fraction": bson.M{"1": 0.1},
	})
	require.NoError(t, err)
	doc := bson.Raw(raw)
	require.NoError(t, object.ValidateItemBalances(doc.Lookup("balances"), map[int64]uint64{1: 0, 2: 0, 3: 50}))
	require.NoError(t, object.ValidateItemBalances(doc.Lookup("missing"), nil))
	for _, field := range []string{"negative", "null", "false", "true", "string", "fraction"} {
		require.Error(t, object.ValidateItemBalances(doc.Lookup(field), map[int64]uint64{1: 0}), field)
	}
}
