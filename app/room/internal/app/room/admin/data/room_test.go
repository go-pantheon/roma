//go:build integration

package data_test

import (
	"context"
	"os"
	"testing"
	"time"

	dbmongo "github.com/go-pantheon/fabrica-util/data/db/mongo"
	"github.com/go-pantheon/roma/app/room/internal/app/room/admin/data"
	gatedata "github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func newRoomDB(t *testing.T) *mongo.Database {
	t.Helper()
	addr := os.Getenv("ROMA_ROOM_MONGO_ADDR")
	if addr == "" {
		addr = "127.0.0.1:27017"
	}
	name := "roma_room_admin_" + bson.NewObjectID().Hex()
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

type roomNode struct{}

func (roomNode) BootID() string                              { return "admin-test" }
func (roomNode) Valid() bool                                 { return true }
func (roomNode) Retire()                                     {}
func (roomNode) Alive(context.Context, string) (bool, error) { return true, nil }

func TestAdminRoomMongoRepo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := newRoomDB(t)
	admin := data.NewRoomMongoRepo(db)
	const id int64 = 3001
	created := time.Unix(1700000000, 0)
	_, err := db.Collection("room").InsertOne(ctx, bson.M{"id": id, "created_at": created.Unix()})
	require.NoError(t, err)
	{
		_, err := admin.GetByID(ctx, id)
		require.ErrorIs(t, err, mongo.ErrNoDocuments)
	}
	writer := gatedata.NewRoomMongoRepo(db, nil, roomNode{})
	token, seed, err := writer.Acquire(ctx, id, true)
	require.NoError(t, err)
	_, err = admin.GetByID(ctx, id)
	require.ErrorIs(t, err, mongo.ErrNoDocuments)

	saved := space.New(id, 42, 2, created.Unix()+100)
	saved.Version = seed.Version
	require.NoError(t, writer.Save(ctx, token, saved))
	room, err := admin.GetByID(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, room)
	require.Equal(t, id, room.Id)
	require.Equal(t, created.Unix()+100, room.CreatedAt)

	saved.Version++
	saved.Closed, saved.Members = true, nil
	require.NoError(t, writer.Save(ctx, token, saved))
	room, err = admin.GetByID(ctx, id)
	require.ErrorIs(t, err, mongo.ErrNoDocuments)
	require.Nil(t, room)
	{
		_, err := admin.GetByID(ctx, id+1)
		require.ErrorIs(t, err, mongo.ErrNoDocuments)
		_, err = admin.GetByID(ctx, 0)
		require.ErrorContains(t, err, "room id is required")
	}
}

func TestAdminRejectsUnmigratedRoom(t *testing.T) {
	t.Parallel()
	db := newRoomDB(t)
	old := space.New(3001, 42, 2, 1700000100)
	_, err := db.Collection("spaces").InsertOne(t.Context(), old)
	require.NoError(t, err)
	room, err := data.NewRoomMongoRepo(db).GetByID(t.Context(), old.ID)
	require.ErrorContains(t, err, "invalid room snapshot")
	require.Nil(t, room)
}
