//go:build d2lab

package service

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	admindata "github.com/go-pantheon/roma/app/player/internal/app/user/admin/data"
	"github.com/go-pantheon/roma/app/player/internal/app/user/directory"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/data"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func labDirectory(t *testing.T) *pg.DB {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("D2_POSTGRES_DSN"))
	if err != nil || cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.User != "d2" || cfg.ConnConfig.Database != "postgres" || len(cfg.ConnConfig.Fallbacks) > 0 {
		t.Fatal("isolated D2 PostgreSQL required")
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("cannot open D2 PostgreSQL")
	}
	t.Cleanup(pool.Close)
	return pg.NewDB(pool)
}

func directoryReservation() bson.M {
	return bson.M{"version": int64(0), "initializing": true, "sid": int64(0), "server_version": "test", "modules": bson.M{}}
}

func TestPlayerDirectoryLab(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.db = l.db.Client().Database("directory_" + l.id)
	ctx := t.Context()
	player := l.start(t)
	repo, err := data.NewUserMongoRepo(l.db, player.node, l.index)
	require.NoError(t, err)
	admin := admindata.NewUserMongoRepo(l.db, slog.Default(), l.index)
	idx := directory.New(l.index, l.db.Name())
	set := func(name string) bson.M {
		return bson.M{"initializing": false, "sid": int32(5), "server_version": "", "modules": bson.M{"basic": bson.M{"basic": &dbv1.UserBasicProto{Name: name}}}}
	}
	for _, id := range []int64{72, 17, 53, 9} {
		tok, _, e := repo.Acquire(ctx, id, directoryReservation())
		require.NoError(t, e)
		if id == 9 {
			require.NoError(t, repo.Release(ctx, id, tok, 0))
			continue
		}
		require.NoError(t, repo.Save(ctx, id, tok, 0, set("同名")))
		require.NoError(t, repo.Save(ctx, id, tok, 1, set("同名")))
		require.NoError(t, repo.Release(ctx, id, tok, 2))
		tok, _, e = repo.Acquire(ctx, id, nil)
		require.NoError(t, e)
		require.NoError(t, repo.Save(ctx, id, tok, 2, set("同名")))
		require.NoError(t, repo.Release(ctx, id, tok, 3))
		var v int64
		require.NoError(t, l.index.QueryRowContext(ctx, "SELECT version FROM player_directory WHERE scope=$1 AND id=$2", l.db.Name(), id).Scan(&v))
		require.Equal(t, int64(1), v, "unchanged checkpoints must not advance the projection")
	}
	tok, _, err := repo.Acquire(ctx, 53, nil)
	require.NoError(t, err)
	require.NoError(t, repo.Save(ctx, 53, tok, 3, set("新名")))
	require.NoError(t, repo.Release(ctx, 53, tok, 4))
	require.NoError(t, idx.Publish(ctx, 53, 2, "迟到"))
	require.NoError(t, directory.New(l.index, "other_"+l.id).Publish(ctx, 4, 1, "同名"))
	page := func(offset int64, name string, total int64, want ...int64) {
		t.Helper()
		conds := map[life.ModuleKey]*dbv1.UserModuleProto{}
		if name != "" {
			conds["basic"] = (&dbv1.UserBasicProto{Name: name}).Wrap()
		}
		got, n, e := admin.GetList(ctx, offset, 2, conds, nil)
		require.NoError(t, e)
		require.Equal(t, total, n)
		require.Len(t, got, len(want))
		for i, u := range got {
			require.Equal(t, want[i], u.Id)
			require.Equal(t, int64(5), u.Sid)
			require.Empty(t, u.ServerVersion)
			if name != "" {
				require.Equal(t, name, u.Modules["basic"].GetBasic().Name)
			}
		}
	}
	var version int64
	require.NoError(t, l.index.QueryRowContext(ctx, "SELECT version FROM player_directory WHERE scope=$1 AND id=53", l.db.Name()).Scan(&version))
	require.Equal(t, int64(4), version)
	page(0, "", 3, 17, 53)
	page(2, "", 3, 72)
	page(3, "", 3)
	page(0, "同名", 2, 17, 72)
	page(0, "新名", 1, 53)
	page(0, "迟到", 0)
	page(0, "同", 0)

	// Simulate a committed insert with no projection acknowledgement.
	_, err = l.index.ExecContext(ctx, "UPDATE player_directory SET version=0,name=NULL WHERE scope=$1 AND id=17", l.db.Name())
	require.NoError(t, err)
	admin = admindata.NewUserMongoRepo(l.db, slog.Default(), l.index)
	page(0, "同名", 2, 17, 72)
	require.NoError(t, l.index.QueryRowContext(ctx, "SELECT version FROM player_directory WHERE scope=$1 AND id=72", l.db.Name()).Scan(&version))
	require.Equal(t, int64(1), version, "repair must leave an unchanged name alone")
	onlyStatus := []life.ModuleKey{"status"}
	filter := map[life.ModuleKey]*dbv1.UserModuleProto{"basic": (&dbv1.UserBasicProto{Name: "新名"}).Wrap()}
	rows, total, err := admin.GetList(ctx, 0, 1, filter, onlyStatus)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, rows, 1)
	require.NotContains(t, rows[0].Modules, "basic")
	for id := int64(101); id <= 111; id++ {
		require.NoError(t, idx.Register(ctx, id))
	}
	admin = admindata.NewUserMongoRepo(l.db, slog.Default(), l.index)
	before := l.reads.Load()
	started := time.Now()
	for range 4 {
		page(0, "不存在", 0)
	}
	batches := 1 + int32(time.Since(started)/time.Second)
	require.Positive(t, l.reads.Load()-before)
	require.LessOrEqual(t, l.reads.Load()-before, 8*batches)
	require.Zero(t, l.scans.Load())
}

func TestPlayerDirectoryMigrationLab(t *testing.T) {
	t.Parallel()
	// Each batch leaves one of the eight repair slots for the live player.
	t.Run("ownership", func(t *testing.T) {
		t.Parallel()
		checkMigration(t, "ownership", []func(bson.M){
			func(doc bson.M) { delete(doc, "ownership") },
			func(doc bson.M) { delete(doc["ownership"].(bson.M), "activation") },
			func(doc bson.M) { doc["ownership"].(bson.M)["boot"] = "" },
			func(doc bson.M) { delete(doc["ownership"].(bson.M), "change") },
			func(doc bson.M) { delete(doc, "initializing") },
			func(doc bson.M) { doc["initializing"] = "false" },
			func(doc bson.M) { doc["initializing"] = bson.A{false} },
		})
	})
	t.Run("fields", func(t *testing.T) {
		t.Parallel()
		checkMigration(t, "fields", []func(bson.M){
			func(doc bson.M) { delete(doc, "sid") },
			func(doc bson.M) { delete(doc, "server_version") },
			func(doc bson.M) { doc["sid"] = nil },
			func(doc bson.M) { doc["sid"] = 5.0 },
			func(doc bson.M) { doc["sid"] = true },
			func(doc bson.M) { doc["server_version"] = nil },
			func(doc bson.M) { delete(doc, "modules") },
		})
	})
}

func checkMigration(t *testing.T, group string, mutations []func(bson.M)) {
	t.Helper()
	l := newLab(t)
	l.db = l.db.Client().Database("migration_" + group + "_" + l.id)
	ctx := t.Context()
	player := l.start(t)
	repo, err := data.NewUserMongoRepo(l.db, player.node, l.index)
	require.NoError(t, err)
	admin := admindata.NewUserMongoRepo(l.db, slog.Default(), l.index)
	idx := directory.New(l.index, l.db.Name())
	coll := l.db.Collection("user")
	const active = int64(17)
	token, _, err := repo.Acquire(ctx, active, directoryReservation())
	require.NoError(t, err)
	set := bson.M{"initializing": false, "sid": int64(5), "server_version": "test", "modules": bson.M{"basic": bson.M{"basic": &dbv1.UserBasicProto{Name: "live"}}}}
	require.NoError(t, repo.Save(ctx, active, token, 0, set))

	raw, err := coll.FindOne(ctx, bson.M{"id": active}).Raw()
	require.NoError(t, err)
	for i, mutate := range mutations {
		id := int64(i + 1)
		var doc, meta bson.M
		require.NoError(t, bson.Unmarshal(raw, &doc))
		require.NoError(t, bson.Unmarshal(raw.Lookup("ownership").Document(), &meta))
		doc["ownership"] = meta
		delete(doc, "_id")
		doc["id"] = id
		mutate(doc)
		_, err = coll.InsertOne(ctx, doc)
		require.NoError(t, err)
		require.NoError(t, idx.Register(ctx, id))
		for _, mods := range [][]life.ModuleKey{nil, {"basic"}} {
			u := &dbv1.UserProto{Id: id}
			if admin.GetByID(ctx, u, mods) == nil || len(u.Modules) != 0 {
				t.Errorf("unmigrated id %d exposed with mods %v", id, mods)
			}
		}
	}
	_, err = l.index.ExecContext(ctx, "UPDATE player_directory SET version=0,name=NULL WHERE scope=$1 AND id=$2", l.db.Name(), active)
	require.NoError(t, err)
	before := l.updates.Load()
	rows, total, err := admin.GetList(ctx, 0, 8, nil, []life.ModuleKey{"basic"})
	require.NoError(t, err)
	ids, n, err := idx.Page(ctx, 0, 8, nil)
	require.NoError(t, err)
	require.Equal(t, []int64{active}, ids, "only the live committed neighbor can be repaired")
	require.Equal(t, int64(1), n)
	require.Equal(t, n, total)
	require.Len(t, rows, 1)
	require.Equal(t, int64(5), rows[0].Sid)
	require.Equal(t, "test", rows[0].ServerVersion)
	require.Equal(t, "live", rows[0].Modules["basic"].GetBasic().Name)
	require.Equal(t, before, l.updates.Load())
	require.True(t, repo.Valid(token))
	require.NoError(t, repo.Save(ctx, active, token, 1, set))
	require.NoError(t, repo.Release(ctx, active, token, 2))
	u := &dbv1.UserProto{Id: active}
	require.NoError(t, admin.GetByID(ctx, u, nil))
	require.Equal(t, int64(2), u.Version)
	require.Zero(t, l.scans.Load())
}
