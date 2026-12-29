package ownership

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLegacyPlayerSavePreservesDevAdminMarker(t *testing.T) {
	t.Parallel()
	token := Token{Epoch: 4, BootID: "local", ActivationID: "player"}
	row := bson.M{"version": int64(100)}
	store := fixture(script{apply: func(o *operation) (bson.Raw, error) {
		filter, update := o.mutation("id")
		require.Equal(t, row["version"], filter["version"])
		require.Len(t, update, 2)
		require.Equal(t, bson.M{"version": int64(1)}, update["$inc"])
		var set bson.M
		require.NoError(t, bson.Unmarshal(update["$set"].(bson.Raw), &set))
		if o.version == 101 {
			require.NotContains(t, set, "dev_admin_initialized")
		}
		maps.Copy(row, set)
		row["version"] = o.version + 1
		return nil, nil
	}})
	store.active.Store(token, int64(17))
	require.NoError(t, store.Save(t.Context(), 17, token, 100, bson.M{
		"initializing": false, "modules": bson.M{}, "dev_admin_initialized": true,
	}))
	require.Equal(t, true, row["dev_admin_initialized"])

	// A previous server version only checkpoints the fields it knows.
	require.NoError(t, store.Save(t.Context(), 17, token, 101, bson.M{
		"initializing": false, "modules": bson.M{}, "sid": int64(5), "server_version": "old",
	}))
	require.Equal(t, int64(102), row["version"])
	require.Equal(t, int64(5), row["sid"])
	require.Equal(t, true, row["dev_admin_initialized"])
}
