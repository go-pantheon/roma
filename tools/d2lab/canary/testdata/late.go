// This overlay submits a delayed save at the database boundary after local
// authority has already been removed. Use the production mutation and writer.
package ownership

import (
	"context"
	"crypto/rand"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func CanaryLateSave(ctx context.Context, coll *mongo.Collection, id int64, old Token, version int64) error {
	o := operation{id: id, before: old, after: old, version: version, receipt: rand.Text()}
	if err := o.snapshot(bson.M{"requests": []int64{999999}}); err != nil {
		return err
	}
	_, err := (collection{Collection: coll, key: "_id"}).write(ctx, &o)
	return err
}
