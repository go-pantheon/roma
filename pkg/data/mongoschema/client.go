// Package mongoschema defines the shared Player and Room collection contract.
package mongoschema

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-pantheon/roma/pkg/startup"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	Runtime      = startup.PrimaryMongoRuntimeUser
	Initializer  = startup.PrimaryMongoInitUser
	databaseName = startup.PrimaryDatabase
)

// Target defines the exact expected MongoDB database and role names for a
// logical server. Single-server mode and SID 1 use pantheon / pantheon /
// pantheon_init; multi-SID secondary servers use pantheon_sN / pantheon_sN /
// pantheon_sN_init.
type Target struct {
	Database    string
	RuntimeUser string
	InitUser    string
}

// DefaultTarget returns the single-server / SID 1 MongoDB schema target.
func DefaultTarget() Target {
	return Target{
		Database:    databaseName,
		RuntimeUser: Runtime,
		InitUser:    Initializer,
	}
}

// TargetFromStorage builds a MongoDB schema target from a resolved startup.StorageTarget.
func TargetFromStorage(t startup.StorageTarget) Target {
	return Target{
		Database:    t.Database,
		RuntimeUser: t.RuntimeUser,
		InitUser:    t.InitUser,
	}
}

// TargetFor resolves the MongoDB schema target for (sid, multiSID).
func TargetFor(sid startup.ServerID, multiSID bool) (Target, error) {
	db, err := startup.ExpectedMongoDatabase(sid, multiSID)
	if err != nil {
		return Target{}, err
	}
	rtUser, err := startup.ExpectedMongoRuntimeUser(sid, multiSID)
	if err != nil {
		return Target{}, err
	}
	initUser, err := startup.ExpectedMongoInitUser(sid, multiSID)
	if err != nil {
		return Target{}, err
	}
	return Target{
		Database:    db,
		RuntimeUser: rtUser,
		InitUser:    initUser,
	}, nil
}

// TargetFromEnv resolves the MongoDB schema target from PANTHEON_MULTI_SID and PANTHEON_SID.
func TargetFromEnv() (Target, error) {
	st, err := startup.StorageTargetFromEnv()
	if err != nil {
		return Target{}, err
	}
	return TargetFromStorage(st), nil
}

// ValidateRuntimeTarget checks that source and database strictly match target's
// expected database name, runtime user, replica set, and majority safety flags
// without opening a network connection.
func ValidateRuntimeTarget(source, database string, target Target) error {
	_, err := clientOptionsFor(source, database, target.Database, target.RuntimeUser)
	return err
}

// ValidateInitTarget checks that source and database strictly match target's
// expected database name, initializer user, replica set, and majority safety
// flags without opening a network connection.
func ValidateInitTarget(source, database string, target Target) error {
	_, err := clientOptionsFor(source, database, target.Database, target.InitUser)
	return err
}

func validMongoURI(source, database, expectedDB string) (string, error) {
	invalid := errors.New("invalid MongoDB schema target")
	if expectedDB == "" || source == "" || strings.TrimSpace(source) != source ||
		strings.ContainsAny(source, " \t\r\n") ||
		strings.Contains(source, "://") ||
		strings.HasPrefix(source, "//") {
		return "", invalid
	}
	uri := "mongodb://" + source
	u, err := url.Parse(uri)
	if err != nil || u.Opaque != "" || u.Fragment != "" || u.RawPath != "" ||
		u.Path != "/"+expectedDB || database != expectedDB {
		return "", invalid
	}
	return uri, nil
}

func validClientOptions(opts *options.ClientOptions, expectedUser string) bool {
	return expectedUser != "" && opts.Validate() == nil && opts.Auth != nil &&
		opts.Auth.Username == expectedUser && opts.Auth.Password != "" &&
		opts.Auth.AuthSource == "admin" &&
		opts.ReplicaSet != nil && *opts.ReplicaSet == "rs0" &&
		(opts.Direct == nil || !*opts.Direct) &&
		(opts.ReadPreference == nil || opts.ReadPreference.Mode() == readpref.PrimaryMode) &&
		opts.ReadConcern != nil && opts.ReadConcern.Level == "majority" &&
		opts.WriteConcern != nil && opts.WriteConcern.W == "majority" &&
		opts.RetryWrites != nil && !*opts.RetryWrites
}

func clientOptionsFor(source, database, expectedDB, expectedUser string) (*options.ClientOptions, error) {
	uri, err := validMongoURI(source, database, expectedDB)
	if err != nil {
		return nil, err
	}
	opts := options.Client().ApplyURI(uri)
	if !validClientOptions(opts, expectedUser) {
		return nil, errors.New("invalid MongoDB schema target")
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

func (a authInfo) permitsTarget(role, expectedDB string, isInit bool) bool {
	if role == "" || expectedDB == "" || len(a.Users) != 1 || a.Users[0].User != role || a.Users[0].DB != "admin" {
		return false
	}
	actions := []string{"find", "insert", "listIndexes", "update"}
	expected := map[string][]string{"": {"listCollections"}}
	if isInit {
		actions = []string{"createCollection", "createIndex", "find", "listIndexes"}
	} else {
		expected["$cluster"] = []string{"replSetGetStatus"}
	}
	expected["user"], expected["spaces"] = actions, actions
	for _, p := range a.Privileges {
		name, ok := p.Resource["collection"].(string)
		switch {
		case len(p.Resource) == 1 && p.Resource["cluster"] == true:
			name = "$cluster"
		case !ok || name == "$cluster" || len(p.Resource) != 2 || p.Resource["db"] != expectedDB:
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
func openTarget(ctx context.Context, source, database, expectedDB, expectedUser string, isInit bool) (*mongo.Database, error) {
	opts, err := clientOptionsFor(source, database, expectedDB, expectedUser)
	if err != nil {
		return nil, err
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, errors.New("MongoDB schema connection failed")
	}
	db := client.Database(database)
	if !authorizedTarget(ctx, client, expectedUser, expectedDB, isInit) {
		disconnect(db)
		return nil, errors.New("MongoDB identity or privileges unconfirmed")
	}
	return db, nil
}

func authorized(ctx context.Context, client *mongo.Client, role string) bool {
	if role != Runtime && role != Initializer {
		return false
	}
	return authorizedTarget(ctx, client, role, databaseName, role == Initializer)
}

func authorizedTarget(ctx context.Context, client *mongo.Client, role, expectedDB string, isInit bool) bool {
	var status struct {
		AuthInfo authInfo `bson:"authInfo"`
	}
	cmd := bson.D{{Key: "connectionStatus", Value: 1}, {Key: "showPrivileges", Value: true}}
	return client.Database("admin").RunCommand(ctx, cmd).Decode(&status) == nil && status.AuthInfo.permitsTarget(role, expectedDB, isInit)
}

func disconnect(db *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = db.Client().Disconnect(ctx)
}
