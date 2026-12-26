package data

import (
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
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

func projectedPlayer(meta bson.M, version any, closed bool) bson.M {
	return bson.M{
		"id": int64(17), "version": version, "closed": closed, "initializing": false, "ownership": meta,
		"sid": int64(5), "server_version": "test", "modules": bson.M{},
	}
}

func snapshotBSON(t testing.TB, doc bson.M) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func TestProjectedPlayerFields(t *testing.T) {
	t.Parallel()
	doc := projectedPlayer(savedMetadata(), int32(3), false)
	doc["sid"], doc["server_version"] = int32(0), ""
	require.True(t, validPlayerSnapshot(snapshotBSON(t, doc), 17))
	for key, invalid := range map[string][]any{
		"sid":            {nil, 5.0, true, "5"},
		"server_version": {nil, 1, bson.Binary{Data: []byte("test")}},
		"modules":        {nil, bson.A{}, "basic"},
	} {
		doc := projectedPlayer(savedMetadata(), int64(3), false)
		delete(doc, key)
		require.False(t, validPlayerSnapshot(snapshotBSON(t, doc), 17), "missing %s", key)
		for _, value := range invalid {
			doc[key] = value
			require.False(t, validPlayerSnapshot(snapshotBSON(t, doc), 17), "%s = %T", key, value)
		}
	}
}

func TestProjectedPlayerMetadata(t *testing.T) {
	t.Parallel()
	meta := savedMetadata()
	raw := snapshotBSON(t, projectedPlayer(meta, int64(3), false))
	require.True(t, validPlayerSnapshot(raw, 17))
	require.False(t, validPlayerSnapshot(raw, 18))
	require.False(t, validPlayerSnapshot(snapshotBSON(t, projectedPlayer(meta, 0, false)), 17))
	require.False(t, validPlayerSnapshot(snapshotBSON(t, projectedPlayer(meta, 3.0, false)), 17))
	require.False(t, validPlayerSnapshot(snapshotBSON(t, projectedPlayer(meta, 3, true)), 17))
	for key, bad := range map[string]any{
		"epoch": int64(0), "change": "other", "commit": "", "digest": strings.Repeat("g", 64),
	} {
		invalid := savedMetadata()
		invalid[key] = bad
		require.False(t, validPlayerSnapshot(snapshotBSON(t, projectedPlayer(invalid, 3, false)), 17), key)
	}
	meta["boot"], meta["activation"], meta["change"] = "", "", "release"
	require.True(t, validPlayerSnapshot(snapshotBSON(t, projectedPlayer(meta, int32(3), false)), 17))
}

func BenchmarkPlayerSnapshotCheck(b *testing.B) {
	raw := snapshotBSON(b, projectedPlayer(savedMetadata(), int64(3), false))
	b.ReportAllocs()
	for b.Loop() {
		if !validPlayerSnapshot(raw, 17) {
			b.Fatal("valid player rejected")
		}
	}
}
