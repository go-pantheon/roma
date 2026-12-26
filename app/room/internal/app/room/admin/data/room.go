package data

import (
	"context"
	"errors"

	"github.com/go-pantheon/roma/app/room/internal/app/room/admin/domain"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

type roomMongoRepo struct{ coll *mongo.Collection }

func NewRoomMongoRepo(db *mongo.Database) domain.RoomRepo {
	return &roomMongoRepo{coll: db.Collection("spaces", options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()))}
}
func (r *roomMongoRepo) GetByID(ctx context.Context, id int64) (*adminv1.RoomProto, error) {
	if id <= 0 {
		return nil, errors.New("room id is required")
	}
	var record struct{ CreatedAt int64 }
	if err := r.coll.FindOne(ctx, bson.M{"_id": id, "version": bson.M{"$gt": 0}}).Decode(&record); err != nil {
		return nil, err
	}
	return &adminv1.RoomProto{Id: id, CreatedAt: record.CreatedAt}, nil
}
