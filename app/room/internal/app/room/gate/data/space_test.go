//go:build integration

package data_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	dbmongo "github.com/go-pantheon/fabrica-util/data/db/mongo"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"google.golang.org/grpc/metadata"
)

func newRoomDB(t *testing.T) *mongo.Database {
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
	return data.NewRoomMongoRepo(db, index)
}
func fixture(t *testing.T) (*mongo.Database, *redis.Client) {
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

func createSpace(t *testing.T, repo space.Store, id int64) space.State {
	t.Helper()
	cmd := space.Command{ID: id, Actor: 100 + id, Kind: 2, Action: space.Create}
	created, err := space.Execute(t.Context(), repo, cmd, 1700000000+id)
	require.NoError(t, err)
	return created
}

func TestSpaceCreateAndCAS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := newDirectory(t)
	_, err := repo.Load(ctx, 1)
	require.ErrorIs(t, err, space.ErrMissing)
	created := createSpace(t, repo, 1)
	want := space.State{
		ID: 1, Owner: 101, Kind: 2, CreatedAt: 1700000001, Version: 1,
		Members: []space.Member{{UID: 101, JoinedAt: 1700000001}},
	}
	require.Equal(t, want, created)
	got, err := repo.Load(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, want, got)

	duplicate := created
	duplicate.Owner = 999
	require.ErrorIs(t, repo.Commit(ctx, 0, duplicate), space.ErrConflict)
	got, err = repo.Load(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, want, got)

	next := created
	next.Version++
	next.Requests = []int64{42}
	require.NoError(t, repo.Commit(ctx, created.Version, next))
	stale := created
	stale.Version++
	stale.Invitees = []int64{43}
	require.ErrorIs(t, repo.Commit(ctx, created.Version, stale), space.ErrConflict)
	got, err = repo.Load(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, next, got)
}

func TestSpaceListAndClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := newDirectory(t)
	for _, id := range []int64{3, 1, 2} {
		createSpace(t, repo, id)
	}
	_, err := space.Execute(ctx, repo, space.Command{ID: 2, Actor: 42, Action: space.Request}, 1700000010)
	require.NoError(t, err)
	_, err = space.Execute(ctx, repo, space.Command{ID: 2, Actor: 102, Target: 43, Action: space.Invite}, 1700000011)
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
	_, err = space.Execute(ctx, repo, closeCmd, 1700000012)
	require.NoError(t, err)
	_, err = space.Execute(ctx, repo, closeCmd, 1700000013)
	require.NoError(t, err)
	_, err = space.Execute(ctx, repo, space.Command{ID: 2, Actor: 44, Action: space.Request}, 1700000014)
	require.ErrorIs(t, err, space.ErrClosed)
	closed, err := repo.Load(ctx, 2)
	require.NoError(t, err)
	require.True(t, closed.Closed)
	require.Equal(t, int64(4), closed.Version)
	require.Empty(t, closed.Members)
	require.Empty(t, closed.Invitees)
	require.Empty(t, closed.Requests)

	open, err := repo.List(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []space.State{want[0], want[2]}, open)
}

// Hold both writers at version 1 so one must retry against the winner's update.
type concurrentStore struct {
	space.Store
	ready chan struct{}
	start chan struct{}
}

func (s concurrentStore) Commit(ctx context.Context, prev int64, next space.State) error {
	if prev == 1 {
		s.ready <- struct{}{}
		select {
		case <-s.start:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.Commit(ctx, prev, next)
}

func TestSpaceConcurrentRequests(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	repo := newDirectory(t)
	createSpace(t, repo, 1)
	store := concurrentStore{Store: repo, ready: make(chan struct{}, 2), start: make(chan struct{})}
	results := make(chan error, 2)
	for _, actor := range []int64{42, 43} {
		go func() {
			cmd := space.Command{ID: 1, Actor: actor, Action: space.Request}
			_, err := space.Execute(ctx, store, cmd, 1700000010)
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-store.ready:
		case err := <-results:
			t.Fatalf("request exited before both writers reached commit: %v", err)
		}
	}
	close(store.start)
	for range 2 {
		require.NoError(t, <-results)
	}
	got, err := repo.Load(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(3), got.Version)
	require.ElementsMatch(t, []int64{42, 43}, got.Requests)
}

func TestExplicitCreationRetryAndTombstone(t *testing.T) {
	t.Parallel()
	repo := newDirectory(t)
	uc, drain := biz.NewRoomUseCase(repo, placement.Shard{Count: 1})
	defer drain()
	route := func(id string) context.Context {
		return xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxUID, "88", xcontext.CtxOID, id)))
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
	current, err := repo.Load(t.Context(), 89)
	require.NoError(t, err)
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
	down := data.NewRoomMongoRepo(db, unavailable)
	committed := createSpace(t, down, 42)
	repo := data.NewRoomMongoRepo(db, index)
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
	_, err = repo.Load(t.Context(), 42)
	require.NoError(t, err)
	list, err = repo.List(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.EqualValues(t, 42, list[0].ID)
}

func TestDirectPageAfterOfflineClose(t *testing.T) {
	t.Parallel()
	db, index := fixture(t)
	repo := data.NewRoomMongoRepo(db, index)
	for id := int64(1); id <= 5; id++ {
		createSpace(t, repo, id)
	}
	unavailable := redis.NewClient(&redis.Options{Addr: "localhost:0"})
	require.NoError(t, unavailable.Close())
	down := data.NewRoomMongoRepo(db, unavailable)
	_, err := space.Execute(t.Context(), down, space.Command{ID: 1, Actor: 101, Action: space.Close}, 44)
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
	repo := data.NewRoomMongoRepo(db, index)
	rt := space.NewRuntime(repo, func(id int64, err error) { t.Errorf("checkpoint %d: %v", id, err) })
	ctx := t.Context()
	create := space.Command{ID: 42, Actor: 1, Kind: 2, Action: space.Create}
	_, err := rt.Execute(ctx, create, 1)
	require.NoError(t, err)
	pending, err := rt.Execute(ctx, space.Command{ID: 42, Actor: 2, Action: space.Request}, 2)
	require.NoError(t, err)
	deleted, err := index.Del(ctx, "pantheon:rooms:"+db.Name()).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)

	retry, err := rt.Execute(ctx, create, 3)
	require.NoError(t, err)
	require.Equal(t, pending, retry)
	require.NoError(t, rt.Stop(ctx))
	// Read the listing first. A direct load would repair the missing index.
	list, err := repo.List(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, pending.ID, list[0].ID)
	stored, err := repo.Load(ctx, pending.ID)
	require.NoError(t, err)
	require.Equal(t, pending.Version, stored.Version)
	require.Equal(t, pending.Requests, stored.Requests)
}
