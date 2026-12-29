package guild

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const (
	EnvEnabled        = "PANTHEON_GUILD"
	EnvCollectionUUID = "PANTHEON_GUILD_UUID"
	DatabaseName      = "pantheon_guild"
	CollectionName    = "guilds"

	schemaVerifyTimeout = 15 * time.Second
)

// Enabled reports whether PANTHEON_GUILD explicitly activates the guild domain.
// Only unset, "0", and "1" are valid; any other value (including empty string)
// is rejected to prevent silent misconfiguration.
func Enabled() (bool, error) {
	raw, ok := os.LookupEnv(EnvEnabled)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, errors.New("invalid PANTHEON_GUILD")
}

func expectedUUID() ([16]byte, error) {
	var id [16]byte
	raw := os.Getenv(EnvCollectionUUID)
	if len(raw) != 32 {
		return id, errors.New("invalid PANTHEON_GUILD_UUID")
	}
	if _, err := hex.Decode(id[:], []byte(raw)); err != nil || hex.EncodeToString(id[:]) != raw || id == [16]byte{} {
		return [16]byte{}, errors.New("invalid PANTHEON_GUILD_UUID")
	}
	return id, nil
}

// NewProduction initializes the production guild runtime backed by the
// independent pantheon_guild database on the shared Mongo client.
// When PANTHEON_GUILD is unset or "0", it returns (nil, safeCleanup, nil).
// Runtime role performs read-only verification of the pre-created guilds
// collection UUID and _id index and never executes DDL.
func NewProduction(db *mongo.Database, node ownership.Node) (*Runtime, func(), error) {
	enabled, err := Enabled()
	if err != nil {
		return nil, nil, err
	}
	if !enabled {
		return nil, func() {}, nil
	}
	if db == nil || db.Client() == nil || node == nil {
		return nil, nil, errors.New("guild runtime requires Mongo database client and ownership node")
	}
	wantUUID, err := expectedUUID()
	if err != nil {
		return nil, nil, err
	}
	guildDB := db.Client().Database(DatabaseName)
	ctx, cancel := context.WithTimeout(context.Background(), schemaVerifyTimeout)
	defer cancel()
	if err := verifyCollection(ctx, guildDB, wantUUID); err != nil {
		return nil, nil, err
	}
	store := ownership.NewStore(guildDB.Collection(CollectionName), "_id", node)
	rt := New(store, node)
	return rt, rt.Drain, nil
}

func verifyCollection(ctx context.Context, db *mongo.Database, wantUUID [16]byte) error {
	before, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return errors.New("guild MongoDB collection inspection failed")
	}
	if err := verifySpecs(before, wantUUID); err != nil {
		return err
	}
	cursor, err := db.Collection(CollectionName).Indexes().List(ctx)
	if err != nil {
		return errors.New("guild MongoDB index inspection failed")
	}
	var indexes []bson.Raw
	if err := cursor.All(ctx, &indexes); err != nil || !validGuildIndexes(indexes) {
		return errors.New("incompatible MongoDB indexes on guilds")
	}
	after, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return errors.New("guild MongoDB collection inspection failed")
	}
	if err := verifySpecs(after, wantUUID); err != nil {
		return errors.New("guild MongoDB collection identity changed or unconfirmed")
	}
	return nil
}

func verifySpecs(specs []mongo.CollectionSpecification, wantUUID [16]byte) error {
	if len(specs) != 1 {
		return errors.New("unexpected guild MongoDB collections")
	}
	spec := specs[0]
	if spec.Name != CollectionName || spec.Type != "collection" || spec.ReadOnly {
		return errors.New("unexpected guild MongoDB collection specification")
	}
	opts, err := spec.Options.Elements()
	if err != nil || len(opts) != 0 {
		return errors.New("unexpected guild MongoDB collection options")
	}
	if spec.UUID == nil || spec.UUID.Subtype != 4 || len(spec.UUID.Data) != 16 {
		return errors.New("unexpected guild MongoDB collection UUID")
	}
	got := [16]byte(spec.UUID.Data)
	if got == [16]byte{} || got != wantUUID {
		return errors.New("guild MongoDB collection UUID mismatch")
	}
	return nil
}

func validGuildIndexes(indexes []bson.Raw) bool {
	if len(indexes) != 1 {
		return false
	}
	name, _ := indexes[0].Lookup("name").StringValueOK()
	return name == "_id_" && validIDIndex(indexes[0])
}

func validIDIndex(index bson.Raw) bool {
	key, ok := index.Lookup("key").DocumentOK()
	if !ok {
		return false
	}
	keys, err := key.Elements()
	if err != nil || len(keys) != 1 || keys[0].Key() != "_id" {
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
	return (ok || index.Lookup("unique").Type == 0) && !actual
}
