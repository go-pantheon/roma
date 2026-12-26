package admission

import (
	"context"
	"errors"

	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

var errCollectionChanged = errors.New("collection identity lost")

type Probe func(context.Context) error

func identity(specs []mongo.CollectionSpecification, name string) ([16]byte, error) {
	if len(specs) != 1 || specs[0].Name != name || specs[0].Type != "collection" || specs[0].ReadOnly {
		return [16]byte{}, errCollectionChanged
	}
	uuid := specs[0].UUID
	if uuid == nil || uuid.Subtype != 4 || len(uuid.Data) != 16 {
		return [16]byte{}, errCollectionChanged
	}
	return [16]byte(uuid.Data), nil
}

// Dependencies captures this boot's collection UUID before ownership.Start.
// A confirmed drop/replacement is permanent. A timed-out read is inconclusive.
func Dependencies(db *mongo.Database, name string, cache redis.UniversalClient, pg Probe) (Probe, error) {
	primary := db.Client().Database(db.Name(), options.Database().SetReadPreference(readpref.Primary()))
	fetch := func(ctx context.Context) ([16]byte, error) {
		specs, err := primary.ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: name}})
		if err != nil {
			return [16]byte{}, err
		}
		return identity(specs, name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeLimit)
	defer cancel()
	want, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	ping := func(ctx context.Context) error {
		if err := cache.Ping(ctx).Err(); err != nil {
			return err
		}
		if pg != nil {
			return pg(ctx)
		}
		return nil
	}
	if err := ping(ctx); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		current, err := fetch(ctx)
		if err != nil {
			return err
		}
		if current != want {
			return errCollectionChanged
		}
		return ping(ctx)
	}, nil
}
