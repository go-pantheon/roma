package mongoschema

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func UserIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "sid", Value: 1}}},
	}
}

// Init preflights the target before prepare executes the pending SQL DDL.
// MongoDB DDL can survive a failure. Nothing here retries or removes it.
func Init(ctx context.Context, source, database string, prepare func() error) error {
	db, err := open(ctx, source, database, Initializer)
	if err != nil {
		return err
	}
	defer disconnect(db)
	return initialize(ctx, db, prepare)
}

func initialize(ctx context.Context, db *mongo.Database, prepare func() error) error {
	names, err := db.ListCollectionNames(ctx, bson.D{})
	if err != nil || len(names) != 0 {
		return errors.New("MongoDB initialization requires a verified empty database")
	}
	if err := prepare(); err != nil {
		return err
	}
	for _, name := range []string{"user", "spaces"} {
		if err := db.CreateCollection(ctx, name); err != nil {
			return errors.New("MongoDB collection creation unconfirmed")
		}
	}
	if _, err := db.Collection("user").Indexes().CreateMany(ctx, UserIndexes()); err != nil {
		return errors.New("MongoDB index creation unconfirmed")
	}
	return check(ctx, db)
}

func validIndex(index bson.Raw, field string, unique bool) bool {
	key, ok := index.Lookup("key").DocumentOK()
	if !ok {
		return false
	}
	keys, err := key.Elements()
	if err != nil || len(keys) != 1 || keys[0].Key() != field {
		return false
	}
	direction, ok := keys[0].Value().AsInt64OK()
	if !ok || direction != 1 || (keys[0].Value().Type != bson.TypeInt32 && keys[0].Value().Type != bson.TypeInt64) {
		return false
	}
	elements, err := index.Elements()
	if err != nil {
		return false
	}
	for _, elem := range elements {
		switch elem.Key() {
		case "v", "key", "name", "unique":
		default:
			return false
		}
	}
	actual, ok := index.Lookup("unique").BooleanOK()
	return (ok || index.Lookup("unique").Type == 0) && actual == unique
}

func validIndexes(collection string, indexes []bson.Raw) bool {
	want := map[string]string{"_id_": "_id"}
	switch collection {
	case "user":
		want["id_1"], want["sid_1"] = "id", "sid"
	case "spaces":
	default:
		return false
	}
	for _, index := range indexes {
		name, _ := index.Lookup("name").StringValueOK()
		field, ok := want[name]
		if !ok || !validIndex(index, field, name == "id_1") {
			return false
		}
		delete(want, name)
	}
	return len(want) == 0
}

// identity changes even if a dropped collection is recreated with identical indexes.
type identity struct {
	User, Spaces [16]byte
}

func readIDs(ctx context.Context, db *mongo.Database) (identity, error) {
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return identity{}, errors.New("MongoDB collection inspection failed")
	}
	return collectionIDs(specs)
}

func collectionIDs(specs []mongo.CollectionSpecification) (identity, error) {
	invalid := errors.New("unexpected MongoDB collections or options")
	var id identity
	want := map[string]*[16]byte{"user": &id.User, "spaces": &id.Spaces}
	for _, spec := range specs {
		dst := want[spec.Name]
		opts, err := spec.Options.Elements()
		if dst == nil || spec.Type != "collection" || spec.ReadOnly || err != nil || len(opts) != 0 ||
			spec.UUID == nil || spec.UUID.Subtype != 4 || len(spec.UUID.Data) != 16 {
			return identity{}, invalid
		}
		copy(dst[:], spec.UUID.Data)
		delete(want, spec.Name)
	}
	if len(want) != 0 || id.User == id.Spaces {
		return identity{}, invalid
	}
	return id, nil
}

func check(ctx context.Context, db *mongo.Database) error {
	before, err := readIDs(ctx, db)
	if err != nil {
		return err
	}
	for _, name := range []string{"user", "spaces"} {
		cursor, err := db.Collection(name).Indexes().List(ctx)
		if err != nil {
			return errors.New("MongoDB index inspection failed")
		}
		var indexes []bson.Raw
		if err := cursor.All(ctx, &indexes); err != nil || !validIndexes(name, indexes) {
			return errors.New("incompatible MongoDB indexes on " + name)
		}
	}
	after, err := readIDs(ctx, db)
	if err != nil || before != after {
		return errors.New("MongoDB collection identity changed or unconfirmed")
	}
	return nil
}

func Verify(ctx context.Context, source, database string) error {
	db, err := open(ctx, source, database, Runtime)
	if err != nil {
		return err
	}
	defer disconnect(db)
	return check(ctx, db)
}
