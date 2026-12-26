package gate_test

import (
	"context"
	"errors"
	"net"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc"
)

const service = "roma.room.service"
const color = "blue"

type lab struct {
	db    *mongo.Database
	rooms *mongo.Collection
	index *redis.Client
	etcd  *clientv3.Client
}

type localOnly []string

func (l localOnly) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" || !slices.Contains(l, addr) || !regexp.MustCompile(`^127\.0\.0\.1:[1-6][0-9]{4}$`).MatchString(addr) {
		return nil, errors.New("unexpected lab address")
	}
	return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
}

func connectLab(t *testing.T) *lab {
	t.Helper()
	id := os.Getenv("D2_LAB_ID")
	require.Regexp(t, "^[a-f0-9]{32}$", id)
	require.Equal(t, id, os.Getenv("CANARY_VERIFIED"))
	name := os.Getenv("CANARY_DB")
	require.Regexp(t, "^canary_"+id+"_[a-f0-9]{12}$", name)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts := options.Client().ApplyURI(os.Getenv("D2_MONGO_URI")).SetTimeout(4 * time.Second)
	require.NotNil(t, opts.ReplicaSet)
	require.Equal(t, "d2_"+id, *opts.ReplicaSet)
	require.Len(t, opts.Hosts, 3)
	mc, err := mongo.Connect(opts.SetDialer(localOnly(opts.Hosts)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mc.Disconnect(context.Background())) })
	var hello struct {
		SetName  string
		Hosts    []string
		Writable bool `bson:"isWritablePrimary"`
	}
	require.NoError(t, mc.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello))
	require.Equal(t, *opts.ReplicaSet, hello.SetName)
	require.ElementsMatch(t, opts.Hosts, hello.Hosts)
	require.True(t, hello.Writable)
	addr := os.Getenv("D2_REDIS_ADDR")
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("D2_REDIS_PASSWORD"), Dialer: localOnly{addr}.DialContext})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	require.NoError(t, rdb.Ping(ctx).Err())
	endpoint := os.Getenv("D2_ETCD_ENDPOINT")
	ec, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
			return localOnly{endpoint}.DialContext(ctx, "tcp", target)
		})}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ec.Close()) })
	members, err := ec.MemberList(ctx)
	require.NoError(t, err)
	require.Len(t, members.Members, 1)
	require.Equal(t, []string{"http://" + endpoint}, members.Members[0].ClientURLs)
	db := mc.Database(name)
	return &lab{db, db.Collection("spaces"), rdb, ec}
}

func (l *lab) checkEmpty(t *testing.T, ctx context.Context) {
	t.Helper()
	dbs, err := l.db.Client().ListDatabaseNames(ctx, bson.M{"name": l.db.Name()})
	require.NoError(t, err)
	require.Empty(t, dbs)
	n, err := l.index.Exists(ctx, "pantheon:rooms:"+l.db.Name()).Result()
	require.NoError(t, err)
	require.Zero(t, n)
	for _, prefix := range []string{"boots", "challenges"} {
		r, err := l.etcd.Get(ctx, "/pantheon/"+prefix+"/"+l.db.Name()+"/", clientv3.WithPrefix())
		require.NoError(t, err)
		require.Empty(t, r.Kvs)
	}
}

func (l *lab) prepare(t *testing.T) {
	t.Helper()
	l.checkEmpty(t, t.Context())
	require.NoError(t, l.db.CreateCollection(t.Context(), "spaces"))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, l.index.Del(ctx, "pantheon:rooms:"+l.db.Name()).Err())
		require.NoError(t, l.db.Drop(ctx))
		l.checkEmpty(t, ctx)
		t.Log("cleanup database=0 directory=0 boots=0 challenges=0")
	})
}

type generation struct {
	ownership.Node
	store space.Store
	label string
}

func (l *lab) start(t *testing.T, label string) *generation {
	t.Helper()
	node, stop, err := ownership.Start(l.etcd, l.db.Name(), service, color)
	require.NoError(t, err)
	t.Cleanup(stop)
	t.Logf("generation=%s boot=%s color=%s", label, node.BootID(), color)
	return &generation{node, data.NewRoomMongoRepo(l.db, l.index, node), label}
}

// The same business fields are compared on the majority read and on Load.
type row struct {
	space.State `bson:",inline"`
	Meta        struct {
		Epoch                                    int64
		Boot, Activation, Change, Commit, Digest string
	} `bson:"ownership"`
}

func (r row) token() ownership.Token {
	return ownership.Token{Epoch: r.Meta.Epoch, BootID: r.Meta.Boot, ActivationID: r.Meta.Activation}
}

func (l *lab) read(t *testing.T, id int64) row {
	t.Helper()
	raw, err := l.rooms.FindOne(t.Context(), bson.M{"_id": id}).Raw()
	require.NoError(t, err)
	require.True(t, ownership.ValidSavedSnapshot(raw, "_id", id))
	for _, field := range []string{"closed", "members", "requests", "invitees", "createdat", "kind", "owner"} {
		require.NotZero(t, raw.Lookup(field).Type, field)
	}
	var r row
	require.NoError(t, bson.Unmarshal(raw, &r))
	return r
}
