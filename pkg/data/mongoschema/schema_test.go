package mongoschema

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSource(t *testing.T) {
	t.Parallel()
	const source = "pantheon:example@mongo-0:27017,mongo-1:27017,mongo-2:27017/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false"
	if _, err := clientOptions(source, "pantheon", Runtime); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", source + "&directConnection=true", "mongodb://" + source,
		"pantheon:example@localhost/other?authSource=admin&replicaSet=rs0",
		"pantheon:example@localhost/pantheon?authSource=pantheon&replicaSet=rs0"} {
		if _, err := clientOptions(bad, "pantheon", Runtime); err == nil {
			t.Fatal("accepted invalid MongoDB target")
		}
	}
	if _, err := clientOptions(source, "pantheon", Initializer); err == nil {
		t.Fatal("runtime credentials accepted for DDL")
	}
	if _, err := clientOptions(source, "another", Runtime); err == nil {
		t.Fatal("wrong configured database")
	}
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
