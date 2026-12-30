package mongoschema

import (
	"context"
	"encoding/hex"
	"errors"
	"os"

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
func Init(ctx context.Context, source, database string, prepare func() error) (Identity, error) {
	target, err := TargetFromEnv()
	if err != nil {
		return Identity{}, err
	}
	return InitForTarget(ctx, source, database, target, prepare)
}

// InitForTarget initializes an empty MongoDB database bound to an explicit Target.
// When prepare is nil, no SQL DDL callback is invoked (used for multi-SID
// secondary logical servers whose shared PostgreSQL schema is already verified).
func InitForTarget(ctx context.Context, source, database string, target Target, prepare func() error) (Identity, error) {
	if target.Database == "" || target.InitUser == "" {
		return Identity{}, errors.New("invalid MongoDB schema target")
	}
	db, err := openTarget(ctx, source, database, target.Database, target.InitUser, true)
	if err != nil {
		return Identity{}, err
	}
	defer disconnect(db)
	return initialize(ctx, db, prepare)
}

func initialize(ctx context.Context, db *mongo.Database, prepare func() error) (Identity, error) {
	names, err := db.ListCollectionNames(ctx, bson.D{})
	if err != nil || len(names) != 0 {
		return Identity{}, errors.New("MongoDB initialization requires a verified empty database")
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return Identity{}, err
		}
	}
	for _, name := range []string{"user", "spaces"} {
		if err := db.CreateCollection(ctx, name); err != nil {
			return Identity{}, errors.New("MongoDB collection creation unconfirmed")
		}
	}
	original, err := readIDs(ctx, db)
	if err != nil {
		return Identity{}, err
	}
	if _, err := db.Collection("user").Indexes().CreateMany(ctx, UserIndexes()); err != nil {
		return Identity{}, errors.New("MongoDB index creation unconfirmed")
	}
	if err := check(ctx, db, original); err != nil {
		return Identity{}, err
	}
	return original, nil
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

// Identity preserves the MongoDB subtype-4 UUID bytes in wire order.
type Identity struct {
	User, Spaces [16]byte
}

func (id Identity) Valid() bool {
	return id.User != [16]byte{} && id.Spaces != [16]byte{} && id.User != id.Spaces
}

// FormatEnvLines formats the verified collection UUIDs as deployment env lines
// for secondary logical-server initialization output.
func (id Identity) FormatEnvLines() (string, error) {
	if !id.Valid() {
		return "", errors.New("invalid MongoDB collection identity")
	}
	return "PANTHEON_USER_UUID=" + hex.EncodeToString(id.User[:]) + "\n" +
		"PANTHEON_SPACES_UUID=" + hex.EncodeToString(id.Spaces[:]) + "\n", nil
}

// Expected reads the immutable deployment declaration, never the live database.
func Expected() (Identity, error) {
	var id Identity
	decode := func(key string, dst *[16]byte) bool {
		value := os.Getenv(key)
		if len(value) != 32 {
			return false
		}
		_, err := hex.Decode(dst[:], []byte(value))
		return err == nil && hex.EncodeToString(dst[:]) == value
	}
	if !decode("PANTHEON_USER_UUID", &id.User) || !decode("PANTHEON_SPACES_UUID", &id.Spaces) || !id.Valid() {
		return Identity{}, errors.New("invalid MongoDB collection identity declaration")
	}
	return id, nil
}

// CollectionUUID returns the unique named collection in one listCollections snapshot.
func CollectionUUID(specs []mongo.CollectionSpecification, name string) ([16]byte, error) {
	var id [16]byte
	invalid := errors.New("unexpected MongoDB collection identity")
	for _, spec := range specs {
		if spec.Name != name {
			continue
		}
		if id != [16]byte{} || spec.Type != "collection" || spec.ReadOnly ||
			spec.UUID == nil || spec.UUID.Subtype != 4 || len(spec.UUID.Data) != 16 {
			return [16]byte{}, invalid
		}
		id = [16]byte(spec.UUID.Data)
		if id == [16]byte{} {
			return id, invalid
		}
	}
	if id == [16]byte{} {
		return id, invalid
	}
	return id, nil
}

func readIDs(ctx context.Context, db *mongo.Database) (Identity, error) {
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return Identity{}, errors.New("MongoDB collection inspection failed")
	}
	return collectionIDs(specs)
}

func collectionIDs(specs []mongo.CollectionSpecification) (Identity, error) {
	invalid := errors.New("unexpected MongoDB collections or options")
	if len(specs) != 2 {
		return Identity{}, invalid
	}
	for _, spec := range specs {
		opts, err := spec.Options.Elements()
		if err != nil || len(opts) != 0 {
			return Identity{}, invalid
		}
	}
	user, err := CollectionUUID(specs, "user")
	if err != nil {
		return Identity{}, err
	}
	spaces, err := CollectionUUID(specs, "spaces")
	if err != nil || user == spaces {
		return Identity{}, invalid
	}
	return Identity{User: user, Spaces: spaces}, nil
}

func check(ctx context.Context, db *mongo.Database, want Identity) error {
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
	if err != nil || want != after {
		return errors.New("MongoDB collection identity changed or unconfirmed")
	}
	return nil
}

func Verify(ctx context.Context, source, database string) error {
	target, err := TargetFromEnv()
	if err != nil {
		return err
	}
	return VerifyForTarget(ctx, source, database, target)
}

// VerifyForTarget verifies the MongoDB collection identities, indexes, and
// runtime privileges against an explicit logical-server Target.
func VerifyForTarget(ctx context.Context, source, database string, target Target) error {
	if target.Database == "" || target.RuntimeUser == "" {
		return errors.New("invalid MongoDB schema target")
	}
	want, err := Expected()
	if err != nil {
		return err
	}
	db, err := openTarget(ctx, source, database, target.Database, target.RuntimeUser, false)
	if err != nil {
		return err
	}
	defer disconnect(db)
	return verify(ctx, db, want)
}

func verify(ctx context.Context, db *mongo.Database, want Identity) error {
	before, err := readIDs(ctx, db)
	if err != nil || before != want {
		return errors.New("MongoDB collection identity mismatch")
	}
	return check(ctx, db, want)
}
