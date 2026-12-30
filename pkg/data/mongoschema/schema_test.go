package mongoschema

import (
	"testing"

	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSource(t *testing.T) {
	t.Parallel()
	const source = "pantheon:example@mongo-0:27017,mongo-1:27017,mongo-2:27017/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
	def := DefaultTarget()
	require.NoError(t, ValidateRuntimeTarget(source, "pantheon", def))
	for _, bad := range []string{"", source + "&directConnection=true", "mongodb://" + source,
		"pantheon:example@localhost/other?authSource=admin&replicaSet=rs0",
		"pantheon:example@localhost/pantheon?authSource=pantheon&replicaSet=rs0"} {
		require.Error(t, ValidateRuntimeTarget(bad, "pantheon", def), "accepted invalid MongoDB target")
	}
	require.Error(t, ValidateInitTarget(source, "pantheon", def), "runtime credentials accepted for DDL")
	require.Error(t, ValidateRuntimeTarget(source, "another", def), "wrong configured database")
}

func rawIndex(t *testing.T, name, field string, extra ...bson.E) bson.Raw {
	t.Helper()
	doc := bson.D{{Key: "name", Value: name}, {Key: "key", Value: bson.D{{Key: field, Value: 1}}}, {Key: "v", Value: 2}}
	b, err := bson.Marshal(append(doc, extra...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIndexContract(t *testing.T) {
	t.Parallel()
	pk := rawIndex(t, "_id_", "_id")
	unique := bson.E{Key: "unique", Value: true}
	id := rawIndex(t, "id_1", "id", unique)
	sid := rawIndex(t, "sid_1", "sid")
	if !validIndexes("spaces", []bson.Raw{pk}) || !validIndexes("user", []bson.Raw{sid, id, pk}) {
		t.Fatal("valid indexes rejected")
	}
	for _, bad := range [][]bson.Raw{
		nil, {pk, id}, {pk, id, id}, {pk, id, sid, sid},
		{pk, rawIndex(t, "id_1", "sid", unique), sid},
		{pk, rawIndex(t, "id_1", "id"), sid},
		{pk, id, rawIndex(t, "sid_1", "sid", unique)},
		{pk, rawIndex(t, "id_1", "id", unique, bson.E{Key: "sparse", Value: true}), sid},
		{pk, rawIndex(t, "id_1", "id", unique, bson.E{Key: "partialFilterExpression", Value: bson.M{"id": 1}}), sid},
	} {
		if validIndexes("user", bad) {
			t.Fatal("wrong index definition accepted")
		}
	}
	if validIndexes("spaces", []bson.Raw{pk, id}) {
		t.Fatal("conflicting spaces index accepted")
	}
}

func TestMultiSIDTargetAndOptions(t *testing.T) {
	t.Parallel()

	single7, err := TargetFor(7, false)
	require.NoError(t, err)
	require.Equal(t, DefaultTarget(), single7)

	multi1, err := TargetFor(1, true)
	require.NoError(t, err)
	require.Equal(t, DefaultTarget(), multi1)

	multi7, err := TargetFor(7, true)
	require.NoError(t, err)
	require.Equal(t, Target{
		Database:    "pantheon_s7",
		RuntimeUser: "pantheon_s7",
		InitUser:    "pantheon_s7_init",
	}, multi7)

	const (
		rtS7   = "pantheon_s7:example@mongo-0:27017,mongo-1:27017/pantheon_s7?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
		initS7 = "pantheon_s7_init:example@mongo-0:27017,mongo-1:27017/pantheon_s7?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
		rtS1   = "pantheon:example@mongo-0:27017,mongo-1:27017/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
		initS1 = "pantheon_init:example@mongo-0:27017,mongo-1:27017/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
	)

	require.NoError(t, ValidateRuntimeTarget(rtS7, "pantheon_s7", multi7))
	require.NoError(t, ValidateInitTarget(initS7, "pantheon_s7", multi7))
	require.NoError(t, ValidateRuntimeTarget(rtS1, "pantheon", single7))
	require.NoError(t, ValidateInitTarget(initS1, "pantheon", single7))

	// Cross-DB, cross-role, and single-server mismatch cases must all fail closed.
	require.Error(t, ValidateRuntimeTarget(rtS1, "pantheon", multi7))
	require.Error(t, ValidateRuntimeTarget(rtS7, "pantheon", multi7))
	require.Error(t, ValidateRuntimeTarget(initS7, "pantheon_s7", multi7))
	require.Error(t, ValidateInitTarget(rtS7, "pantheon_s7", multi7))
	require.Error(t, ValidateInitTarget(initS1, "pantheon", multi7))
	require.Error(t, ValidateRuntimeTarget(rtS7, "pantheon_s7", single7))
	require.Error(t, ValidateRuntimeTarget("pantheon:example@mongo-0/pantheon_s7?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false", "pantheon_s7", multi7))
	require.Error(t, ValidateRuntimeTarget(" "+rtS7, "pantheon_s7", multi7))

	_, err = TargetFor(0, true)
	require.ErrorIs(t, err, startup.ErrInvalidServerID)
}
