package admission

import (
	"context"
	"errors"

	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

var errCollectionChanged = errors.New("collection identity lost")

type Probe func(context.Context) error

func identity(specs []mongo.CollectionSpecification, name string) ([16]byte, error) {
	id, err := mongoschema.CollectionUUID(specs, name)
	if err != nil {
		return [16]byte{}, errCollectionChanged
	}
	return id, nil
}

// Both services pin both declared UUIDs before ownership.Start and on refresh.
// A confirmed drop/replacement is permanent. A timed-out read is inconclusive.
func Dependencies(db *mongo.Database, name string, cache redis.UniversalClient, pg Probe) (Probe, error) {
	want, err := mongoschema.Expected()
	if err != nil {
		return nil, err
	}
	if name != "user" && name != "spaces" {
		return nil, errCollectionChanged
	}
	primary := db.Client().Database(db.Name(), options.Database().SetReadPreference(readpref.Primary()))
	check := func(ctx context.Context) error {
		specs, err := primary.ListCollectionSpecifications(ctx, bson.D{})
		if err != nil {
			return errors.New("MongoDB collection inspection failed")
		}
		user, err := identity(specs, "user")
		if err != nil || user != want.User {
			return errCollectionChanged
		}
		spaces, err := identity(specs, "spaces")
		if err != nil || spaces != want.Spaces || len(specs) != 2 {
			return errCollectionChanged
		}
		if err := cache.Ping(ctx).Err(); err != nil {
			return err
		}
		if pg != nil {
			return pg(ctx)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeLimit)
	defer cancel()
	if err := check(ctx); err != nil {
		return nil, err
	}
	return check, nil
}
