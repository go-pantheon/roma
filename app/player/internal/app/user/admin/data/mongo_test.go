package data

import (
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPlayerListBounds(t *testing.T) {
	t.Parallel()
	type filter = map[life.ModuleKey]*dbv1.UserModuleProto
	valid := (&dbv1.UserBasicProto{Name: "玩家"}).Wrap()
	name, err := listFilter(0, profile.MaxPageSize, filter{"basic": valid})
	require.NoError(t, err)
	require.Equal(t, "玩家", *name)
	name, err = listFilter(200, 1, nil)
	require.NoError(t, err)
	require.Nil(t, name)
	for _, f := range []filter{{"basic": nil}, {"basic": {}}, {"other": valid}, {"basic": valid, "status": valid}} {
		_, err = listFilter(0, 10, f)
		require.Error(t, err)
	}
	for _, bounds := range [][2]int64{{-1, 1}, {0, 0}, {0, -1}, {0, profile.MaxPageSize + 1}} {
		_, err = listFilter(bounds[0], bounds[1], nil)
		require.Error(t, err)
	}
}

func savedMetadata() bson.M {
	return bson.M{
		"epoch": int64(2), "boot": "live", "activation": "token", "change": "token",
		"commit": "save", "digest": strings.Repeat("af", 32),
	}
}

func projectedSnapshot(t testing.TB, meta bson.M, version any, closed bool) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(bson.M{
		"id": int64(17), "version": version, "closed": closed, "initializing": false, "ownership": meta,
	})
	require.NoError(t, err)
	return raw
}

func TestProjectedPlayerMetadata(t *testing.T) {
	t.Parallel()
	meta := savedMetadata()
	raw := projectedSnapshot(t, meta, int64(3), false)
	require.True(t, ownership.ValidSavedSnapshot(raw, "id", 17))
	require.False(t, ownership.ValidSavedSnapshot(raw, "id", 18))
	require.False(t, ownership.ValidSavedSnapshot(projectedSnapshot(t, meta, 0, false), "id", 17))
	require.False(t, ownership.ValidSavedSnapshot(projectedSnapshot(t, meta, 3.0, false), "id", 17))
	require.False(t, ownership.ValidSavedSnapshot(projectedSnapshot(t, meta, 3, true), "id", 17))
	for key, bad := range map[string]any{
		"epoch": int64(0), "change": "other", "commit": "", "digest": strings.Repeat("g", 64),
	} {
		invalid := savedMetadata()
		invalid[key] = bad
		require.False(t, ownership.ValidSavedSnapshot(projectedSnapshot(t, invalid, 3, false), "id", 17), key)
	}
	meta["boot"], meta["activation"], meta["change"] = "", "", "release"
	require.True(t, ownership.ValidSavedSnapshot(projectedSnapshot(t, meta, int32(3), false), "id", 17))
}

func BenchmarkPlayerSnapshotCheck(b *testing.B) {
	raw := projectedSnapshot(b, savedMetadata(), int64(3), false)
	b.ReportAllocs()
	for b.Loop() {
		if !ownership.ValidSavedSnapshot(raw, "id", 17) {
			b.Fatal("valid player rejected")
		}
	}
}
