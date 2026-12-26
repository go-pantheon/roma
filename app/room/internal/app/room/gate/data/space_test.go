//go:build integration

package data_test

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	dbmongo "github.com/go-pantheon/fabrica-util/data/db/mongo"
	admindata "github.com/go-pantheon/roma/app/room/internal/app/room/admin/data"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"google.golang.org/grpc/metadata"
)

func newRoomDB(t testing.TB) *mongo.Database {
	t.Helper()
	addr := os.Getenv("ROMA_ROOM_MONGO_ADDR")
	if addr == "" {
		addr = "127.0.0.1:27017"
	}
	name := "roma_room_gate_" + bson.NewObjectID().Hex()
	db, disconnect, err := dbmongo.New(t.Context(), addr, name)
	require.NoError(t, err)
	t.Cleanup(disconnect)

	existing, err := db.Client().ListDatabaseNames(t.Context(), bson.M{"name": name})
	require.NoError(t, err)
	require.Empty(t, existing, "refusing to reuse an existing database")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, db.Drop(ctx))
	})
	return db
}

func newDirectory(t *testing.T) domain.Directory {
	t.Helper()
	db, index := fixture(t)
	return data.NewRoomMongoRepo(db, index, new(localNode))
}
func fixture(t testing.TB) (*mongo.Database, *redis.Client) {
	t.Helper()
	db := newRoomDB(t)
	addr := os.Getenv("ROMA_ROOM_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	index := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("ROMA_ROOM_REDIS_PASSWORD")})
	key := "pantheon:rooms:" + db.Name()
	exists, err := index.Exists(t.Context(), key).Result()
	require.NoError(t, err)
	require.Zero(t, exists)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, index.Del(ctx, key).Err())
		require.NoError(t, index.Close())
	})
	return db, index
}

type localNode struct{ retired atomic.Bool }

func (*localNode) BootID() string                                { return "integration" }
func (n *localNode) Valid() bool                                 { return !n.retired.Load() }
func (n *localNode) Retire()                                     { n.retired.Store(true) }
func (n *localNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

func execute(t testing.TB, repo space.Store, c space.Command, now int64) (space.State, error) {
	t.Helper()
	rt := space.NewRuntime(repo, func(_ int64, err error) { t.Error(err) })
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()
	a, err := rt.Bind(t.Context(), c.ID, c.Action == space.Create)
	if err != nil {
		return space.State{}, err
	}
	return rt.Execute(t.Context(), a, c, now)
}

func primary(db *mongo.Database) *mongo.Collection {
	return db.Collection("spaces", options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()))
}

func stored(t *testing.T, db *mongo.Database, id int64) space.State {
	t.Helper()
	var s space.State
	require.NoError(t, primary(db).FindOne(t.Context(), bson.M{"_id": id}).Decode(&s))
	return s
}

func createSpace(t testing.TB, repo space.Store, id int64) space.State {
	t.Helper()
	cmd := space.Command{ID: id, Actor: 100 + id, Kind: 2, Action: space.Create}
	created, err := execute(t, repo, cmd, 1700000000+id)
	require.NoError(t, err)
	return created
}

func TestSpaceCreateAndCAS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	_, _, err := repo.Acquire(ctx, 1, false)
	require.ErrorIs(t, err, ownership.ErrMissing)
	created := createSpace(t, repo, 1)
	want := space.State{ID: 1, Owner: 101, Kind: 2, CreatedAt: 1700000001, Version: 1, Members: []space.Member{{UID: 101, JoinedAt: 1700000001}}}
	require.Equal(t, want, created)
	require.Equal(t, want, stored(t, db, 1))
	token, got, err := repo.Acquire(ctx, 1, true)
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, _, err = repo.Acquire(ctx, 1, true)
	var held *ownership.OwnedError
	require.ErrorAs(t, err, &held)
	require.Equal(t, token.BootID, held.BootID)
	duplicate := created
	duplicate.Owner = 999
	duplicate.Version = 0
	old := token
	old.Epoch--
	require.ErrorIs(t, repo.Save(ctx, old, duplicate), ownership.ErrFenced)
	require.Equal(t, want, stored(t, db, 1))
	next := created
	next.Requests = []int64{42}
	require.NoError(t, repo.Save(ctx, token, next))
	next.Version++
	stale := created
	stale.Invitees = []int64{43}
	require.ErrorIs(t, repo.Save(ctx, token, stale), ownership.ErrUnknown)
	require.False(t, repo.Valid(token))
	require.Equal(t, next, stored(t, db, 1))
}

func TestRoomReadsRequireSavedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	admin := admindata.NewRoomMongoRepo(db)
	created := createSpace(t, repo, 42)
	coll := primary(db)
	filter := bson.M{"_id": created.ID}
	saved, err := coll.FindOne(ctx, filter).Raw()
	require.NoError(t, err)
	room, err := admin.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, created.CreatedAt, room.CreatedAt)

	for _, field := range []string{
		"ownership", "ownership.epoch", "ownership.boot", "ownership.activation",
		"ownership.change", "ownership.commit", "ownership.digest", "owner", "kind", "createdat", "version", "closed",
	} {
		result, err := coll.UpdateOne(ctx, filter, bson.M{"$unset": bson.M{field: ""}})
		require.NoError(t, err)
		require.EqualValues(t, 1, result.ModifiedCount, field)
		page, err := repo.List(ctx, 0, 1)
		require.ErrorContains(t, err, "invalid room snapshot", field)
		require.Empty(t, page, field)
		room, err := admin.GetByID(ctx, created.ID)
		require.ErrorContains(t, err, "invalid room snapshot", field)
		require.Nil(t, room, field)
		_, err = coll.ReplaceOne(ctx, filter, saved)
		require.NoError(t, err)
	}
	// Invalid metadata must not cause the directory to prune an open room.
	page, err := repo.List(ctx, 0, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, created.ID, page[0].ID)
}

func BenchmarkRoomReads(b *testing.B) {
	db, index := fixture(b)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	admin := admindata.NewRoomMongoRepo(db)
	created := createSpace(b, repo, 42)
	b.Run("admin", func(b *testing.B) {
		for b.Loop() {
			room, err := admin.GetByID(b.Context(), created.ID)
			if err != nil || room == nil || room.Id != created.ID || room.CreatedAt != created.CreatedAt {
				b.Fatalf("admin read failed: %v, %v", room, err)
			}
		}
	})
	b.Run("list", func(b *testing.B) {
		for b.Loop() {
			page, err := repo.List(b.Context(), 0, 1)
			if err != nil || len(page) != 1 || page[0].ID != created.ID || page[0].Owner != created.Owner {
				b.Fatalf("list read failed: %v, %v", page, err)
			}
		}
	})
}

func TestSpaceListAndClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := newDirectory(t)
	for _, id := range []int64{3, 1, 2} {
		createSpace(t, repo, id)
	}
	_, err := execute(t, repo, space.Command{ID: 2, Actor: 42, Action: space.Request}, 1700000010)
	require.NoError(t, err)
	_, err = execute(t, repo, space.Command{ID: 2, Actor: 102, Target: 43, Action: space.Invite}, 1700000011)
	require.NoError(t, err)

	want := []space.State{
		{ID: 1, Kind: 2, Owner: 101, CreatedAt: 1700000001},
		{ID: 2, Kind: 2, Owner: 102, CreatedAt: 1700000002},
		{ID: 3, Kind: 2, Owner: 103, CreatedAt: 1700000003},
	}
	page, err := repo.List(ctx, 1, 1)
	require.NoError(t, err)
	require.Equal(t, want[1:2], page)

	closeCmd := space.Command{ID: 2, Actor: 102, Action: space.Close}
	rt := space.NewRuntime(repo, func(_ int64, e error) { t.Error(e) })
	a, err := rt.Bind(ctx, 2, false)
	require.NoError(t, err)
	_, err = rt.Execute(ctx, a, closeCmd, 1700000012)
	require.NoError(t, err)
	_, err = rt.Execute(ctx, a, closeCmd, 1700000013)
	require.NoError(t, err)
	_, err = rt.Execute(ctx, a, space.Command{ID: 2, Actor: 44, Action: space.Request}, 1700000014)
	require.ErrorIs(t, err, space.ErrClosed)
	require.NoError(t, rt.Stop(ctx))
	token, closed, err := repo.Acquire(ctx, 2, true)
	require.ErrorIs(t, err, ownership.ErrClosed)
	require.Zero(t, token)
	require.True(t, closed.Closed)
	require.Equal(t, int64(4), closed.Version)
	require.Empty(t, closed.Members)
	require.Empty(t, closed.Invitees)
	require.Empty(t, closed.Requests)

	open, err := repo.List(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []space.State{want[0], want[2]}, open)
}

// Race cold writers at the same revision. Only one may activate and serve both users.
func TestSpaceConcurrentRequests(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	createSpace(t, repo, 1)
	rt := space.NewRuntime(repo, func(_ int64, e error) { t.Error(e) })
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, actor := range []int64{42, 43} {
		go func() {
			<-start
			a, err := rt.Bind(ctx, 1, false)
			if err == nil {
				defer rt.Unbind(a)
				_, err = rt.Execute(ctx, a, space.Command{ID: 1, Actor: actor, Action: space.Request}, 1700000010)
			}
			results <- err
		}()
	}
	close(start)
	for range 2 {
		require.NoError(t, <-results)
	}
	require.NoError(t, rt.Stop(ctx))
	got := stored(t, db, 1)
	require.GreaterOrEqual(t, got.Version, int64(2))
	require.LessOrEqual(t, got.Version, int64(3))
	require.ElementsMatch(t, []int64{42, 43}, got.Requests)
	var meta struct {
		Ownership struct {
			Epoch int64
			Boot  string
		}
	}
	require.NoError(t, primary(db).FindOne(ctx, bson.M{"_id": int64(1)}).Decode(&meta))
	require.EqualValues(t, 2, meta.Ownership.Epoch)
	require.Empty(t, meta.Ownership.Boot)
}

func TestExplicitCreationRetryAndTombstone(t *testing.T) {
	t.Parallel()
	db, index := fixture(t)
	node := new(localNode)
	repo := data.NewRoomMongoRepo(db, index, node)
	uc, drain := biz.NewRoomUseCase(repo, node)
	defer drain()
	route := func(id string) context.Context {
		ctx := xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxUID, "88", xcontext.CtxOID, id)))
		b, err := uc.Bind(ctx, false, true)
		require.NoError(t, err)
		t.Cleanup(b.Close)
		return b.Context(ctx)
	}
	create := space.Command{Action: space.Create, Kind: 2}
	first, err := uc.Execute(route("88"), create)
	require.NoError(t, err)
	require.EqualValues(t, 88, first.ID)
	_, err = uc.Execute(route("88"), space.Command{Action: space.Close, ID: 88})
	require.NoError(t, err)
	_, err = uc.Execute(route("88"), create)
	require.ErrorIs(t, err, space.ErrClosed)
	second, err := uc.Execute(route("89"), create)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	again, err := uc.Execute(route("89"), create)
	require.NoError(t, err)
	require.Equal(t, second, again)
	_, err = uc.Execute(route("88"), space.Command{Action: space.Close, ID: first.ID})
	require.NoError(t, err)
	current := stored(t, db, 89)
	require.Equal(t, second.ID, current.ID)
	require.False(t, current.Closed)
}

func TestInt64DirectoryOrder(t *testing.T) {
	t.Parallel()
	repo := newDirectory(t)
	const high int64 = 1 << 60
	for _, id := range []int64{high + 1, high, 11, 2} {
		createSpace(t, repo, id)
	}
	rooms, err := repo.List(t.Context(), 0, 10)
	require.NoError(t, err)
	require.Len(t, rooms, 4)
	for i, id := range []int64{2, 11, high, high + 1} {
		require.Equal(t, id, rooms[i].ID)
	}
}

func TestRecoverDirectoryAfterOutage(t *testing.T) {
	t.Parallel()
	db, index := fixture(t)
	unavailable := redis.NewClient(&redis.Options{Addr: "localhost:0"})
	require.NoError(t, unavailable.Close())
	down := data.NewRoomMongoRepo(db, unavailable, new(localNode))
	committed := createSpace(t, down, 42)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	list, err := repo.List(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Empty(t, list)
	retried := createSpace(t, repo, 42)
	require.Equal(t, committed, retried)
	key := "pantheon:rooms:" + db.Name()
	require.NoError(t, index.ZAdd(t.Context(), key, redis.Z{Member: "0000000000000000001"}).Err())
	list, err = repo.List(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.EqualValues(t, 42, list[0].ID)
	require.NoError(t, index.Del(t.Context(), key).Err())
	rt := space.NewRuntime(repo, func(_ int64, e error) { t.Error(e) })
	a, err := rt.Bind(t.Context(), 42, false)
	require.NoError(t, err)
	count, err := index.ZCard(t.Context(), key).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.NoError(t, index.Del(t.Context(), key).Err())
	_, err = rt.Load(t.Context(), a)
	require.NoError(t, err)
	exists, err := index.Exists(t.Context(), key).Result()
	require.NoError(t, err)
	require.Zero(t, exists, "resident detail recreated the missing directory")
	_, err = rt.Execute(t.Context(), a, space.Command{Action: space.Create, Actor: 142, ID: 42, Kind: 2}, 1)
	require.NoError(t, err)
	require.NoError(t, rt.Stop(t.Context()))
	list, err = repo.List(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.EqualValues(t, 42, list[0].ID)
}

func TestDirectPageAfterOfflineClose(t *testing.T) {
	t.Parallel()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	for id := int64(1); id <= 5; id++ {
		createSpace(t, repo, id)
	}
	unavailable := redis.NewClient(&redis.Options{Addr: "localhost:0"})
	require.NoError(t, unavailable.Close())
	down := data.NewRoomMongoRepo(db, unavailable, new(localNode))
	_, err := execute(t, down, space.Command{ID: 1, Actor: 101, Action: space.Close}, 44)
	require.NoError(t, err)
	page, err := repo.List(t.Context(), 2, 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.EqualValues(t, 4, page[0].ID)
	require.EqualValues(t, 5, page[1].ID)
}

func TestCreateRetryRepairsDirectoryDuringCheckpointDelay(t *testing.T) {
	t.Parallel()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	rt := space.NewRuntime(repo, func(id int64, err error) { t.Errorf("checkpoint %d: %v", id, err) })
	ctx := t.Context()
	create := space.Command{ID: 42, Actor: 1, Kind: 2, Action: space.Create}
	a, err := rt.Bind(ctx, 42, true)
	require.NoError(t, err)
	_, err = rt.Execute(ctx, a, create, 1)
	require.NoError(t, err)
	pending, err := rt.Execute(ctx, a, space.Command{ID: 42, Actor: 2, Action: space.Request}, 2)
	require.NoError(t, err)
	deleted, err := index.Del(ctx, "pantheon:rooms:"+db.Name()).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)

	retry, err := rt.Execute(ctx, a, create, 3)
	require.NoError(t, err)
	require.Equal(t, pending.Requests, retry.Requests)
	require.Equal(t, pending.ID, retry.ID)
	require.NoError(t, rt.Stop(ctx))
	// Check the listing before another activation can repair the index.
	list, err := repo.List(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, pending.ID, list[0].ID)
	saved := stored(t, db, pending.ID)
	require.Equal(t, pending.Version+1, saved.Version)
	require.Equal(t, pending.Requests, saved.Requests)
}
