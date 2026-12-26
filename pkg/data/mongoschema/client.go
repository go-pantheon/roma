// Package mongoschema defines the shared Player and Room collection contract.
package mongoschema

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	Runtime      = "pantheon"
	Initializer  = "pantheon_init"
	databaseName = "pantheon"
)

func clientOptions(source, database, role string) (*options.ClientOptions, error) {
	invalid := errors.New("invalid MongoDB schema target")
	uri := "mongodb://" + source
	u, err := url.Parse(uri)
	if err != nil || u.Path != "/"+databaseName || database != databaseName ||
		(role != Runtime && role != Initializer) {
		return nil, invalid
	}
	opts := options.Client().ApplyURI(uri)
	if opts.Validate() != nil || opts.Auth == nil || opts.Auth.Username != role ||
		opts.Auth.Password == "" || opts.Auth.AuthSource != "admin" ||
		opts.ReplicaSet == nil || *opts.ReplicaSet != "rs0" || (opts.Direct != nil && *opts.Direct) ||
		(opts.ReadPreference != nil && opts.ReadPreference.Mode() != readpref.PrimaryMode) ||
		opts.ReadConcern == nil || opts.ReadConcern.Level != "majority" ||
		opts.WriteConcern == nil || opts.WriteConcern.W != "majority" ||
		opts.RetryWrites == nil || *opts.RetryWrites {
		return nil, invalid
	}
	return opts.SetRetryReads(false), nil
}

type privilege struct {
	Resource bson.M
	Actions  []string
}

type authInfo struct {
	Users      []struct{ User, DB string } `bson:"authenticatedUsers"`
	Privileges []privilege                 `bson:"authenticatedUserPrivileges"`
}

func (a authInfo) permits(role string) bool {
	if len(a.Users) != 1 || a.Users[0].User != role || a.Users[0].DB != "admin" {
		return false
	}
	actions := []string{"find", "insert", "listIndexes", "update"}
	expected := map[string][]string{"": {"listCollections"}}
	switch role {
	case Initializer:
		actions = []string{"createCollection", "createIndex", "find", "listIndexes"}
	case Runtime:
		expected["$cluster"] = []string{"replSetGetStatus"}
	default:
		return false
	}
	expected["user"], expected["spaces"] = actions, actions
	for _, p := range a.Privileges {
		name, ok := p.Resource["collection"].(string)
		switch {
		case len(p.Resource) == 1 && p.Resource["cluster"] == true:
			name = "$cluster"
		case !ok || name == "$cluster" || len(p.Resource) != 2 || p.Resource["db"] != databaseName:
			return false
		}
		slices.Sort(p.Actions)
		if len(p.Actions) == 0 || !slices.Equal(expected[name], p.Actions) {
			return false
		}
		delete(expected, name)
	}
	return len(expected) == 0
}

// open checks effective privileges on the authenticated connection. Never
// propagate driver errors that may contain the URI or credential material.
func open(ctx context.Context, source, database, role string) (*mongo.Database, error) {
	opts, err := clientOptions(source, database, role)
	if err != nil {
		return nil, err
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, errors.New("MongoDB schema connection failed")
	}
	db := client.Database(database)
	if !authorized(ctx, client, role) {
		disconnect(db)
		return nil, errors.New("MongoDB identity or privileges unconfirmed")
	}
	return db, nil
}

func authorized(ctx context.Context, client *mongo.Client, role string) bool {
	var status struct {
		AuthInfo authInfo `bson:"authInfo"`
	}
	cmd := bson.D{{Key: "connectionStatus", Value: 1}, {Key: "showPrivileges", Value: true}}
	return client.Database("admin").RunCommand(ctx, cmd).Decode(&status) == nil && status.AuthInfo.permits(role)
}

func disconnect(db *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = db.Client().Disconnect(ctx)
}
