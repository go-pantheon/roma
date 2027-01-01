package guild

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	EnvEnabled          = "PANTHEON_GUILD"
	EnvWriteV1          = "PANTHEON_GUILD_WRITE_V1"
	EnvMongoSource      = "PANTHEON_GUILD_MONGO_SOURCE"
	EnvCollectionUUID   = "PANTHEON_GUILD_UUID"
	PrimaryDatabaseName = "pantheon"
	DatabaseName        = "pantheon_guild"
	CollectionName      = "guilds"
	RuntimeUser         = "pantheon_guild"
	AuthSource          = "admin"
	ReplicaSet          = "rs0"

	schemaVerifyTimeout = 15 * time.Second
	disconnectTimeout   = 3 * time.Second
)

var (
	errAuthFailed       = errors.New("guild MongoDB identity or privileges unconfirmed")
	errCollectionFailed = errors.New("guild MongoDB collection inspection failed")
	errIndexFailed      = errors.New("incompatible MongoDB indexes on guilds")
)

// Enabled reports whether PANTHEON_GUILD explicitly activates the guild domain.
// Only unset, "0", and "1" are valid; any other value (including empty string)
// is rejected to prevent silent misconfiguration.
func Enabled() (bool, error) {
	cfg, err := startup.LoadRuntimeConfigFromEnv()
	if err != nil {
		return false, err
	}
	return cfg.GuildEnabled, nil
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

func parseStrictQuery(raw string) (map[string]string, error) {
	if raw == "" || strings.Contains(raw, ";") {
		return nil, errors.New("invalid guild MongoDB query")
	}
	seen := make(map[string]string)
	for part := range strings.SplitSeq(raw, "&") {
		rawKey, rawVal, ok := strings.Cut(part, "=")
		if !ok || rawKey == "" || rawVal == "" {
			return nil, errors.New("invalid guild MongoDB query")
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil || key != rawKey {
			return nil, errors.New("invalid guild MongoDB query")
		}
		val, err := url.QueryUnescape(rawVal)
		if err != nil || val == "" {
			return nil, errors.New("invalid guild MongoDB query")
		}
		lower := strings.ToLower(key)
		if _, dup := seen[lower]; dup {
			return nil, errors.New("duplicate guild MongoDB query option")
		}
		seen[lower] = val
	}
	return seen, nil
}

func validateGuildURI(source string) (string, error) {
	invalid := errors.New("invalid guild MongoDB target")
	if source == "" || strings.TrimSpace(source) != source ||
		strings.ContainsAny(source, " \t\r\n") ||
		strings.Contains(source, "://") ||
		strings.HasPrefix(source, "//") ||
		!strings.HasPrefix(source, RuntimeUser+":") {
		return "", invalid
	}
	uri := "mongodb://" + source
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "mongodb" || u.Opaque != "" || u.Fragment != "" ||
		u.RawPath != "" || u.Host == "" || u.Path != "/"+DatabaseName || u.User == nil {
		return "", invalid
	}
	pw, hasPW := u.User.Password()
	if u.User.Username() != RuntimeUser || !hasPW || pw == "" {
		return "", invalid
	}
	query, err := parseStrictQuery(u.RawQuery)
	if err != nil || !validGuildQuery(query) {
		return "", invalid
	}
	return uri, nil
}

func validGuildQuery(query map[string]string) bool {
	return len(query) == 6 &&
		query["authsource"] == AuthSource &&
		query["replicaset"] == ReplicaSet &&
		query["readpreference"] == "primary" &&
		query["readconcernlevel"] == "majority" &&
		query["w"] == "majority" &&
		query["retrywrites"] == "false"
}

func validGuildClientOptions(opts *options.ClientOptions) bool {
	return opts.Validate() == nil && len(opts.Hosts) > 0 && opts.Auth != nil &&
		opts.Auth.Username == RuntimeUser && opts.Auth.Password != "" && opts.Auth.AuthSource == AuthSource &&
		opts.ReplicaSet != nil && *opts.ReplicaSet == ReplicaSet &&
		(opts.Direct == nil || !*opts.Direct) &&
		(opts.LoadBalanced == nil || !*opts.LoadBalanced) &&
		opts.ReadPreference != nil && opts.ReadPreference.Mode() == readpref.PrimaryMode &&
		opts.ReadConcern != nil && opts.ReadConcern.Level == "majority" &&
		opts.WriteConcern != nil && opts.WriteConcern.W == "majority" &&
		(opts.WriteConcern.Journal == nil || *opts.WriteConcern.Journal) &&
		opts.RetryWrites != nil && !*opts.RetryWrites &&
		(opts.RetryReads == nil || !*opts.RetryReads)
}

func guildClientOptions(source string) (*options.ClientOptions, error) {
	uri, err := validateGuildURI(source)
	if err != nil {
		return nil, err
	}
	opts := options.Client().ApplyURI(uri)
	if !validGuildClientOptions(opts) {
		return nil, errors.New("invalid guild MongoDB target")
	}
	return opts.SetReadPreference(readpref.Primary()).SetRetryReads(false), nil
}

type guildAuthUser struct {
	User string `bson:"user"`
	DB   string `bson:"db"`
}

type guildPrivilege struct {
	Resource bson.M   `bson:"resource"`
	Actions  []string `bson:"actions"`
}

type guildAuthInfo struct {
	Users      []guildAuthUser  `bson:"authenticatedUsers"`
	Privileges []guildPrivilege `bson:"authenticatedUserPrivileges"`
}

func (a guildAuthInfo) permits() bool {
	if len(a.Users) != 1 || a.Users[0].User != RuntimeUser || a.Users[0].DB != AuthSource {
		return false
	}
	expected := map[string][]string{
		"":             {"listCollections"},
		CollectionName: {"find", "insert", "listIndexes", "update"},
	}
	for _, p := range a.Privileges {
		if len(p.Resource) != 2 {
			return false
		}
		dbName, okDB := p.Resource["db"].(string)
		collName, okColl := p.Resource["collection"].(string)
		if !okDB || !okColl || dbName != DatabaseName {
			return false
		}
		want, ok := expected[collName]
		if !ok {
			return false
		}
		actions := slices.Clone(p.Actions)
		slices.Sort(actions)
		if len(actions) == 0 || !slices.Equal(want, actions) {
			return false
		}
		delete(expected, collName)
	}
	return len(expected) == 0
}

func authorizedGuild(ctx context.Context, client *mongo.Client) bool {
	var status struct {
		AuthInfo guildAuthInfo `bson:"authInfo"`
	}
	cmd := bson.D{{Key: "connectionStatus", Value: 1}, {Key: "showPrivileges", Value: true}}
	return client.Database(AuthSource).RunCommand(ctx, cmd).Decode(&status) == nil && status.AuthInfo.permits()
}

func disconnectClient(client *mongo.Client) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
	defer cancel()
	if err := client.Disconnect(ctx); err != nil {
		slog.Error("guild MongoDB disconnect failed", "kind", sli.ClassifyError(err))
	}
}

// NewProduction initializes the production guild runtime backed by a dedicated
// MongoDB client authenticated as admin.pantheon_guild against pantheon_guild.
// When PANTHEON_GUILD is unset or "0", it neither reads guild Mongo settings
// nor opens a connection and returns (nil, safeCleanup, nil).
// The primary db handle is only checked to confirm db.Name() matches the
// logical server's expected primary Mongo database (pantheon in single-server
// mode / SID 1, pantheon_sN when PANTHEON_MULTI_SID=1 and SID=N) and is never
// used to access guild data. Startup verifies exact five runtime privileges,
// collection UUID, and _id index on the same dedicated connection without
// executing DDL, and holds that connection until Drain completes before
// bounded disconnect.
func NewProduction(db *mongo.Database, node ownership.Node) (*Runtime, func(), error) {
	return NewProductionWithDirectory(db, nil, nil, node)
}

// NewProductionWithDirectory initializes the guild runtime with its dedicated
// MongoDB store, optional Redis directory projection, and periodic expired
// applicant sweeper cancelled during shutdown cleanup.
func NewProductionWithDirectory(db *mongo.Database, rdb redis.UniversalClient, label *conf.Label, node ownership.Node) (*Runtime, func(), error) {
	rt, baseCleanup, err := openProduction(db, node, nil)
	if err != nil || rt == nil {
		return rt, baseCleanup, err
	}
	if rdb != nil {
		scope := "default"
		if label != nil && (label.GetProfile() != "" || label.GetColor() != "") {
			scope = fmt.Sprintf("%s:%s", label.GetProfile(), label.GetColor())
		}
		rt.SetDirectory(NewRedisDirectory(rdb, scope))
	}
	sweepCtx, cancelSweep := context.WithCancel(context.Background())
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case now := <-ticker.C:
				_, _ = rt.SweepActiveExpiredApplicants(sweepCtx, now.Unix())
			}
		}
	}()
	cleanup := sync.OnceFunc(func() {
		cancelSweep()
		<-sweepDone
		baseCleanup()
	})
	return rt, cleanup, nil
}

func openProduction(
	db *mongo.Database,
	node ownership.Node,
	configure func(*options.ClientOptions) error,
) (*Runtime, func(), error) {
	return openProductionWithHealth(db, node, configure, HealthOptions{
		Interval:  defaultProbeInterval,
		Timeout:   defaultProbeTimeout,
		Freshness: defaultProbeFreshness,
		InitialOK: true,
	})
}

func openProductionWithHealth(
	db *mongo.Database,
	node ownership.Node,
	configure func(*options.ClientOptions) error,
	healthOpts HealthOptions,
) (*Runtime, func(), error) {
	target, err := startup.StorageTargetFromEnv()
	if err != nil {
		return nil, nil, err
	}
	enabled, err := Enabled()
	if err != nil {
		return nil, nil, err
	}
	if !enabled {
		return nil, func() {}, nil
	}
	if db == nil || db.Client() == nil || db.Name() != target.Database || node == nil {
		return nil, nil, errors.New("guild runtime requires expected primary Mongo database and ownership node")
	}
	wantUUID, err := expectedUUID()
	if err != nil {
		return nil, nil, err
	}
	source, ok := os.LookupEnv(EnvMongoSource)
	if !ok {
		return nil, nil, errors.New("missing PANTHEON_GUILD_MONGO_SOURCE")
	}
	opts, err := guildClientOptions(source)
	if err != nil {
		return nil, nil, err
	}
	if configure != nil {
		if err := configure(opts); err != nil {
			return nil, nil, errors.New("guild MongoDB connection failed")
		}
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, nil, errors.New("guild MongoDB connection failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), schemaVerifyTimeout)
	defer cancel()
	if err := verifyDependency(ctx, client, wantUUID); err != nil {
		disconnectClient(client)
		return nil, nil, err
	}
	guildDB := client.Database(DatabaseName)
	guildColl := guildDB.Collection(CollectionName)
	store := ownership.NewStore(guildColl, "_id", node)
	probe := func(pctx context.Context) error {
		return verifyDependency(pctx, client, wantUUID)
	}
	rt := NewWithProbe(store, node, probe, healthOpts)
	rt.SetAuthoritativeReader(newMongoAuthoritativeReader(guildColl))
	writeV1, err := WriteV1Enabled()
	if err != nil {
		disconnectClient(client)
		return nil, nil, err
	}
	rt.SetWriteV1(writeV1)
	cleanup := sync.OnceFunc(func() {
		rt.Drain()
		disconnectClient(client)
	})
	return rt, cleanup, nil
}

func newMongoAuthoritativeReader(coll *mongo.Collection) func(context.Context, int64) (State, error) {
	return func(ctx context.Context, id int64) (State, error) {
		raw, err := coll.FindOne(ctx, bson.M{"_id": id}).Raw()
		if errors.Is(err, mongo.ErrNoDocuments) {
			return State{}, ownership.ErrMissing
		}
		if err != nil {
			return State{}, err
		}
		return decodeGuild(raw, id)
	}
}

func verifyDependency(ctx context.Context, client *mongo.Client, wantUUID [16]byte) error {
	if !authorizedGuild(ctx, client) {
		return errAuthFailed
	}
	return verifyCollection(ctx, client.Database(DatabaseName), wantUUID)
}

func verifyCollection(ctx context.Context, db *mongo.Database, wantUUID [16]byte) error {
	before, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return errCollectionFailed
	}
	if err := verifySpecs(before, wantUUID); err != nil {
		return err
	}
	cursor, err := db.Collection(CollectionName).Indexes().List(ctx)
	if err != nil {
		return errIndexFailed
	}
	var indexes []bson.Raw
	if err := cursor.All(ctx, &indexes); err != nil || !validGuildIndexes(indexes) {
		return errIndexFailed
	}
	after, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return errCollectionFailed
	}
	if err := verifySpecs(after, wantUUID); err != nil {
		return errCollectionFailed
	}
	return nil
}

func verifySpecs(specs []mongo.CollectionSpecification, wantUUID [16]byte) error {
	got, err := mongoschema.CollectionUUID(specs, CollectionName)
	if err != nil || got != wantUUID {
		return errCollectionFailed
	}
	for _, spec := range specs {
		if spec.Name != CollectionName {
			continue
		}
		opts, err := spec.Options.Elements()
		if err != nil || len(opts) != 0 {
			return errCollectionFailed
		}
	}
	return nil
}

func validGuildIndexes(indexes []bson.Raw) bool {
	foundID := false
	for _, idx := range indexes {
		name, _ := idx.Lookup("name").StringValueOK()
		if name != "_id_" {
			continue
		}
		if foundID || !validIDIndex(idx) {
			return false
		}
		foundID = true
	}
	return foundID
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
