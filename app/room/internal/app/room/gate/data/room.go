package data

import (
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

type roomMongoRepo struct {
	spaces *mongo.Collection
	index  redis.UniversalClient
	key    string
}

func NewRoomMongoRepo(db *mongo.Database, index redis.UniversalClient) domain.Directory {
	opts := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority())
	return &roomMongoRepo{spaces: db.Collection("spaces", opts), index: index, key: "pantheon:rooms:" + db.Name()}
}
