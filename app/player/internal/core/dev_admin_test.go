package core

import (
	"errors"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/gamedata"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var loadAdminCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../gen/gamedata/json") })

func TestDevAdminCheckpointAndReload(t *testing.T) {
	t.Parallel()
	loadAdminCatalog()
	item := gamedata.GetResourceItemData(1)
	ctx := t.Context()
	r := &pausedUser{doc: committedPlayer(t)}
	require.NotContains(t, r.doc, "dev_admin_initialized")
	load := func() *UserPersister {
		t.Helper()
		p, born, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
		require.NoError(t, err)
		require.False(t, born)
		return p.(*UserPersister)
	}

	p := load()
	require.False(t, p.user.DevAdminInitialized)
	require.NoError(t, p.user.Storage().AddItem(item, 100_000_000))
	p.user.DevAdminInitialized = true
	r.failure = errors.New("checkpoint rejected")
	require.ErrorIs(t, p.Save(ctx), r.failure)
	require.Equal(t, int64(100), p.user.Version)
	require.NotContains(t, r.doc, "dev_admin_initialized")
	require.NoError(t, p.Release(ctx))

	r.failure = nil
	p = load()
	require.False(t, p.user.DevAdminInitialized)
	require.Empty(t, p.user.Storage().Items)
	require.NoError(t, p.user.Storage().AddItem(item, 100_000_000))
	p.user.DevAdminInitialized = true
	require.NoError(t, p.Save(ctx))
	require.Equal(t, true, r.doc["dev_admin_initialized"])
	require.NoError(t, p.Release(ctx))

	p = load()
	require.True(t, p.user.DevAdminInitialized)
	require.Equal(t, uint64(100_000_000), p.user.Storage().Items[1].Amount())
	require.NoError(t, p.user.Storage().SubItem(item, 7))
	require.NoError(t, p.Save(ctx))
	require.NoError(t, p.Release(ctx))

	p = load()
	require.True(t, p.user.DevAdminInitialized)
	require.Equal(t, uint64(99_999_993), p.user.Storage().Items[1].Amount())
	require.Equal(t, []int64{100, 100, 101}, r.writes)
	require.NoError(t, p.Release(ctx))
}

func TestDevAdminExplicitFalse(t *testing.T) {
	t.Parallel()
	r := &pausedUser{doc: committedPlayer(t)}
	r.doc["dev_admin_initialized"] = false
	p, _, err := newUserPersister(t.Context(), domain.NewUserDomain(r), 17, false)
	require.NoError(t, err)
	user := p.(*UserPersister).user
	require.False(t, user.DevAdminInitialized)
	set, err := EncodePlayerSnapshot(user, new(dbv1.UserProto))
	require.NoError(t, err)
	require.NotContains(t, set, "dev_admin_initialized")
	require.NoError(t, p.Release(t.Context()))
}

func TestDevAdminRejectsInvalidMarker(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]any{"null": nil, "number": 1, "string": "true", "reservation": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc := committedPlayer(t)
			if name == "reservation" {
				doc["initializing"], doc["version"], doc["sid"], doc["modules"] = true, int64(0), int64(0), bson.M{}
			}
			doc["dev_admin_initialized"] = value
			r := &pausedUser{doc: doc}
			p, _, err := newUserPersister(t.Context(), domain.NewUserDomain(r), 17, true)
			require.ErrorContains(t, err, "dev_admin_initialized")
			require.Nil(t, p)
			require.Empty(t, r.writes)
			require.Equal(t, []int64{doc["version"].(int64)}, r.releases)
		})
	}
}
