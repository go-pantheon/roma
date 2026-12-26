package data

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-pantheon/roma/app/room/internal/app/room/admin/domain"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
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
	projection := bson.M{"_id": 1, "version": 1, "closed": 1, "ownership": 1, "kind": 1, "owner": 1, "createdat": 1}
	raw, err := r.coll.FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(projection)).Raw()
	if err != nil {
		return nil, err
	}
	closed, hasClosed := raw.Lookup("closed").BooleanOK()
	version := raw.Lookup("version")
	if closed || (version.Type == bson.TypeInt64 || version.Type == bson.TypeInt32) && version.AsInt64() == 0 {
		return nil, mongo.ErrNoDocuments
	}
	owner, _ := raw.Lookup("owner").Int64OK()
	kind, _ := raw.Lookup("kind").Int64OK()
	createdAt, hasCreatedAt := raw.Lookup("createdat").Int64OK()
	if !hasClosed || owner <= 0 || kind <= 0 || !hasCreatedAt || !ownership.ValidSavedSnapshot(raw, "_id", id) {
		return nil, fmt.Errorf("invalid room snapshot for id %d", id)
	}
	return &adminv1.RoomProto{Id: id, CreatedAt: createdAt}, nil
}
