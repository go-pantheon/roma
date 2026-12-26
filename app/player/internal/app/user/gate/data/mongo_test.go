package data

import (
	"context"
	"errors"
	"testing"

	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type committedStore struct {
	token            ownership.Token
	doc              bson.Raw
	writes, releases int
	err              error
}

func (s *committedStore) Acquire(context.Context, int64, bson.M) (ownership.Token, bson.Raw, error) {
	return s.token, s.doc, nil
}
func (s *committedStore) Valid(t ownership.Token) bool { return t == s.token }
func (s *committedStore) Save(context.Context, int64, ownership.Token, int64, bson.M) error {
	s.writes++
	return s.err
}
func (s *committedStore) Release(context.Context, int64, ownership.Token, int64) error {
	s.releases++
	return nil
}

type writes struct {
	registered int
	versions   []int64
	err        error
}

func (w *writes) Register(context.Context, int64) error { w.registered++; return w.err }
func (w *writes) Publish(_ context.Context, _, v int64, _ string) error {
	w.versions = append(w.versions, v)
	return w.err
}

func snapshot(name string) bson.M {
	return bson.M{"initializing": false, "modules": bson.M{"basic": bson.M{"basic": &dbv1.UserBasicProto{Name: name}}}}
}

func TestDirectoryWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := &committedStore{token: ownership.Token{Epoch: 1, BootID: "n", ActivationID: "a"}}
	idx := new(writes)
	repo := &playerStore{UserRepo: db, index: idx}
	reservation := bson.M{"version": int64(0), "initializing": true}
	raw, err := bson.Marshal(reservation)
	require.NoError(t, err)
	db.doc = raw
	idx.err = errors.New("directory unavailable")
	_, _, err = repo.Acquire(ctx, 17, reservation)
	require.ErrorIs(t, err, idx.err)
	require.Equal(t, 1, db.releases)
	require.Zero(t, db.writes)
	idx.err = nil
	tok, _, err := repo.Acquire(ctx, 17, reservation)
	require.NoError(t, err)
	require.NoError(t, repo.Save(ctx, 17, tok, 0, snapshot("A")))
	require.NoError(t, repo.Save(ctx, 17, tok, 1, snapshot("A")))
	require.NoError(t, repo.Release(ctx, 17, tok, 2))
	_, ok := repo.names.Load(tok)
	require.False(t, ok)

	db.token.ActivationID = "b"
	db.doc, err = bson.Marshal(snapshot("A"))
	require.NoError(t, err)
	tok, _, err = repo.Acquire(ctx, 17, reservation)
	require.NoError(t, err)
	require.Equal(t, 2, idx.registered)
	require.NoError(t, repo.Save(ctx, 17, tok, 2, snapshot("A")))
	idx.err = errors.New("projection lost")
	require.NoError(t, repo.Save(ctx, 17, tok, 3, snapshot("B")))
	require.NoError(t, repo.Save(ctx, 17, tok, 4, snapshot("B")))
	db.err = ownership.ErrUnknown
	require.ErrorIs(t, repo.Save(ctx, 17, tok, 5, snapshot("C")), ownership.ErrUnknown)
	require.Equal(t, 6, db.writes)
	require.Equal(t, []int64{1, 4}, idx.versions)
	require.Equal(t, 2, db.releases)
}

func BenchmarkUnchangedCheckpoint(b *testing.B) {
	db := new(committedStore)
	idx := new(writes)
	repo := &playerStore{UserRepo: db, index: idx}
	repo.names.Store(db.token, "A")
	set := snapshot("A")
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if err := repo.Save(ctx, 17, db.token, int64(db.writes+1), set); err != nil {
			b.Fatal(err)
		}
	}
	require.Empty(b, idx.versions)
}
