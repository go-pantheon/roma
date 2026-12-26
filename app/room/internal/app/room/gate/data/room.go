package data

import (
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

type roomMongoRepo struct {
	spaces *mongo.Collection
	owner  *ownership.Store
	node   ownership.Node
	index  redis.UniversalClient
	key    string
}

func NewRoomMongoRepo(db *mongo.Database, index redis.UniversalClient, node ownership.Node) domain.Directory {
	opts := options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()).SetWriteConcern(writeconcern.Majority())
	coll := db.Collection("spaces", opts)
	return &roomMongoRepo{spaces: coll, node: node, owner: ownership.NewStore(coll, "_id", node), index: index, key: "pantheon:rooms:" + db.Name()}
}
