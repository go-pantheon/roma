//go:build integration

package data_test

import (
	"strings"
	"testing"

	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestColdRoomRejectsIncompleteSnapshotBeforeWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, index := fixture(t)
	node := new(localNode)
	repo := data.NewRoomMongoRepo(db, index, node)
	coll := primary(db)
	for i, field := range []string{"closed", "members", "createdat", "requests", "invitees", "members.0.joinedat", "members.0.uid"} {
		id := int64(i + 1)
		s := createSpace(t, repo, id)
		if field == "closed" {
			var err error
			s, err = execute(t, repo, space.Command{ID: id, Actor: s.Owner, Action: space.Close}, 1700000100)
			require.NoError(t, err)
			require.EqualValues(t, 2, s.Version)
		}
		filter := bson.M{"_id": id}
		result, err := coll.UpdateOne(ctx, filter, bson.M{"$unset": bson.M{field: ""}})
		require.NoError(t, err)
		require.EqualValues(t, 1, result.ModifiedCount, field)

		_, bindErr := execute(t, repo, space.Command{ID: id, Actor: 999, Action: space.Request}, 1700000200)
		raw, err := coll.FindOne(ctx, filter).Raw()
		require.NoError(t, err)
		require.ErrorContains(t, bindErr, "invalid room snapshot", field)
		require.Equal(t, s.Version, raw.Lookup("version").AsInt64(), field)
		require.Zero(t, raw.Lookup(strings.Split(field, ".")...).Type, field)
		require.True(t, node.Valid())
		require.Empty(t, raw.Lookup("ownership", "boot").StringValue(), field)
		require.Empty(t, raw.Lookup("ownership", "activation").StringValue(), field)
	}
}

func TestColdRoomRejectsBrokenTombstone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, index := fixture(t)
	node := new(localNode)
	repo := data.NewRoomMongoRepo(db, index, node)
	s := createSpace(t, repo, 1)
	closed, err := execute(t, repo, space.Command{ID: s.ID, Actor: s.Owner, Action: space.Close}, 1700000100)
	require.NoError(t, err)
	token, got, err := repo.Acquire(ctx, s.ID, true)
	require.ErrorIs(t, err, ownership.ErrClosed)
	require.Zero(t, token)
	require.Equal(t, closed, got)

	_, err = primary(db).UpdateOne(ctx, bson.M{"_id": s.ID}, bson.M{"$unset": bson.M{"members": ""}})
	require.NoError(t, err)
	token, got, err = repo.Acquire(ctx, s.ID, true)
	require.Error(t, err)
	require.NotErrorIs(t, err, ownership.ErrClosed)
	require.Zero(t, token)
	require.Zero(t, got)
	require.True(t, node.Valid())
}

func TestColdRoomRejectsMalformedValues(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, index := fixture(t)
	node := new(localNode)
	repo := data.NewRoomMongoRepo(db, index, node)
	coll := primary(db)
	s := createSpace(t, repo, 1)
	filter := bson.M{"_id": s.ID}
	saved, err := coll.FindOne(ctx, filter).Raw()
	require.NoError(t, err)
	for _, update := range []bson.M{
		{"$unset": bson.M{"owner": ""}}, {"$unset": bson.M{"kind": ""}},
		{"$set": bson.M{"version": int64(0)}},
		{"$set": bson.M{"owner": int64(0)}}, {"$set": bson.M{"kind": int64(-1)}},
		{"$set": bson.M{"createdat": nil}}, {"$set": bson.M{"createdat": 1.0}},
		{"$set": bson.M{"members.0.uid": int64(0)}}, {"$set": bson.M{"members.0.joinedat": nil}},
		{"$set": bson.M{"members": bson.A{nil}}}, {"$set": bson.M{"members": bson.M{}}},
		{"$set": bson.M{"members": bson.A{s.Members[0], bson.M{"uid": int64(42)}}}},
		{"$set": bson.M{"requests": bson.A{nil}}}, {"$set": bson.M{"requests": bson.A{int64(0)}}},
		{"$set": bson.M{"invitees": bson.A{int64(42), 1.0}}}, {"$set": bson.M{"invitees": "invalid"}},
		{"$set": bson.M{"closed": true}},
	} {
		result, err := coll.UpdateOne(ctx, filter, update)
		require.NoError(t, err)
		require.EqualValues(t, 1, result.ModifiedCount, update)
		token, got, err := repo.Acquire(ctx, s.ID, true)
		require.Error(t, err, update)
		require.NotErrorIs(t, err, ownership.ErrClosed, update)
		require.Zero(t, token, update)
		require.Zero(t, got, update)
		require.True(t, node.Valid(), update)
		raw, err := coll.FindOne(ctx, filter).Raw()
		require.NoError(t, err)
		require.Empty(t, raw.Lookup("ownership", "boot").StringValue(), update)
		require.Empty(t, raw.Lookup("ownership", "activation").StringValue(), update)
		_, err = coll.ReplaceOne(ctx, filter, saved)
		require.NoError(t, err)
	}
}

func TestColdRoomReservationAndEmptyRoom(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := newDirectory(t)
	token, s, err := repo.Acquire(ctx, 1, true)
	require.NoError(t, err)
	require.Equal(t, space.State{ID: 1}, s)
	require.NoError(t, repo.Release(ctx, 1, token, 0))
	s = createSpace(t, repo, 1)
	token, _, err = repo.Acquire(ctx, 1, false)
	require.NoError(t, err)
	s.Members = []space.Member{}
	s.Requests = []int64{}
	s.Invitees = []int64{42, 43}
	require.NoError(t, repo.Save(ctx, token, s))
	s.Version++
	require.NoError(t, repo.Release(ctx, 1, token, s.Version))
	token, got, err := repo.Acquire(ctx, 1, false)
	require.NoError(t, err)
	require.Equal(t, s, got)
	require.NoError(t, repo.Release(ctx, 1, token, s.Version))
}

func BenchmarkColdRoomAcquireRelease(b *testing.B) {
	db, index := fixture(b)
	repo := data.NewRoomMongoRepo(db, index, new(localNode))
	s := createSpace(b, repo, 1)
	for b.Loop() {
		token, got, err := repo.Acquire(b.Context(), s.ID, false)
		if err != nil || got.Version != s.Version || !got.Has(s.Owner) {
			b.Fatalf("cold acquire failed: %v, %v", got, err)
		}
		if err := repo.Release(b.Context(), s.ID, token, got.Version); err != nil {
			b.Fatal(err)
		}
	}
}
