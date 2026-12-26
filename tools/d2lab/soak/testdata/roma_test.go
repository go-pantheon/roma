package gate_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/data"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc"
)

type sockets struct{ live atomic.Int64 }
type measuredConn struct {
	net.Conn
	owner *sockets
	once  sync.Once
}

func (c *measuredConn) Close() error {
	c.once.Do(func() { c.owner.live.Add(-1) })
	return c.Conn.Close()
}

func (s *sockets) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := (localDialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	s.live.Add(1)
	return &measuredConn{Conn: c, owner: s}, nil
}

type stores struct {
	warm                        int64
	redisRequests               uint64
	db                          *mongo.Database
	cache                       *redis.Client
	etcd                        *clientv3.Client
	mongoOps, ranges, txns      atomic.Int64
	mongoNet, redisNet, etcdNet sockets
}

func (s *stores) open(t *testing.T) {
	t.Helper()
	name := "soak_" + strings.ToLower(rand.Text())
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.DatabaseName == name {
			s.mongoOps.Add(1)
		}
	}}
	opts := options.Client().ApplyURI(os.Getenv("D2_MONGO_URI")).SetDialer(&s.mongoNet).SetTimeout(4 * time.Second).SetMonitor(monitor)
	require.Equal(t, "d2_"+os.Getenv("D2_LAB_ID"), *opts.ReplicaSet)
	mc, err := mongo.Connect(opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mc.Disconnect(context.Background())) })
	s.db = mc.Database(name)
	require.NoError(t, s.db.CreateCollection(t.Context(), "spaces"))
	t.Cleanup(func() { require.NoError(t, s.db.Drop(context.Background())) })
	s.cache = redis.NewClient(&redis.Options{Addr: os.Getenv("D2_REDIS_ADDR"), Password: os.Getenv("D2_REDIS_PASSWORD"), Dialer: s.redisNet.DialContext})
	t.Cleanup(func() { require.NoError(t, s.cache.Close()) })
	key := "pantheon:rooms:" + name
	count, err := s.cache.Exists(t.Context(), key).Result()
	require.NoError(t, err)
	require.Zero(t, count)
	t.Cleanup(func() { require.NoError(t, s.cache.Del(context.Background(), key).Err()) })
	intercept := func(ctx context.Context, method string, in, out any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if strings.HasSuffix(method, "/Range") {
			s.ranges.Add(1)
		}
		if strings.HasSuffix(method, "/Txn") {
			s.txns.Add(1)
		}
		return invoke(ctx, method, in, out, cc, opts...)
	}
	s.etcd, err = clientv3.New(clientv3.Config{Endpoints: []string{os.Getenv("D2_ETCD_ENDPOINT")}, DialTimeout: 3 * time.Second,
		DialOptions: []grpc.DialOption{grpc.WithChainUnaryInterceptor(intercept), grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return s.etcdNet.DialContext(ctx, "tcp", addr)
		})}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.etcd.Close()) })
}

func (s *stores) sample(t *testing.T, phase string, baseline int64) int64 {
	t.Helper()
	m, r, e := s.mongoNet.live.Load(), s.redisNet.live.Load(), s.etcdNet.live.Load()
	live := m + r + e
	stats := s.cache.PoolStats()
	total := uint64(stats.Hits) + uint64(stats.Misses)
	requests := total - s.redisRequests
	s.redisRequests = total
	ops := s.mongoOps.Swap(0)
	fmt.Printf("SOAK storage phase=%s mongo_ops=%d etcd_range=%d etcd_txn=%d redis_pool_requests=%d mongo_conn=%d redis_conn=%d etcd_conn=%d delta_conn=%d\n",
		phase, ops, s.ranges.Swap(0), s.txns.Swap(0), requests, m, r, e, live-baseline)
	if phase == "drained" {
		require.Zero(t, live)
	} else {
		require.Positive(t, min(m, r, e))
		require.LessOrEqual(t, live, baseline+16)
		require.Positive(t, ops)
		require.Positive(t, requests)
	}
	return live
}

func (s *stores) read(t *testing.T, id int64) record {
	t.Helper()
	var r record
	require.NoError(t, s.db.Collection("spaces").FindOne(t.Context(), bson.M{"_id": id}).Decode(&r))
	require.Equal(t, id, r.ID)
	require.EqualValues(t, 4, r.Kind)
	require.Positive(t, r.CreatedAt)
	require.EqualValues(t, 1, r.T.Epoch)
	require.Empty(t, r.Requests)
	require.Empty(t, r.Invitees)
	return r
}

func (s *stores) hot(t *testing.T, n int, eps []endpoint, seen map[int64]record) {
	t.Helper()
	var owners [2]int
	for i := 1; i < n; i++ {
		id, uid := int64(70+2*i), int64(100+i)
		if i == 1 {
			uid = 17
		}
		r := s.read(t, id)
		require.Equal(t, uid, r.Owner)
		require.False(t, r.Closed)
		if i == 1 {
			require.Len(t, r.Members, 2)
			require.True(t, r.Has(82))
			require.Contains(t, []int64{2, 3}, r.Version)
		} else {
			require.Len(t, r.Members, 1)
			require.EqualValues(t, 1, r.Version)
		}
		require.Equal(t, uid, r.Members[0].UID)
		require.Equal(t, r.CreatedAt, r.Members[0].JoinedAt)
		if eps == nil {
			require.Empty(t, r.T.Boot)
			require.Empty(t, r.T.Activation)
			require.Equal(t, seen[id].State, r.State)
			continue
		}
		require.NotEmpty(t, r.T.Activation)
		switch r.T.Boot {
		case eps[0].Boot:
			owners[0]++
		case eps[1].Boot:
			owners[1]++
		default:
			t.Fatal("unknown room holder")
		}
		if prev, ok := seen[id]; ok {
			require.Equal(t, prev, r)
		}
		seen[id] = r
	}
	if eps != nil {
		fmt.Printf("SOAK durable_hot_keys roma_a=%d roma_b=%d epoch=1 readers=%d\n", owners[0], owners[1], n)
		require.Positive(t, min(owners[0], owners[1]))
	}
}

func (s *stores) verifyEnd(t *testing.T, n, rotations int, seen map[int64]record) {
	t.Helper()
	s.hot(t, n, nil, seen)
	for i := range rotations {
		id := int64(1000 + i)
		r := s.read(t, id)
		require.Equal(t, id, r.Owner)
		require.EqualValues(t, 2, r.Version)
		require.True(t, r.Closed)
		require.Empty(t, r.Members)
		require.Empty(t, r.T.Boot)
		require.Empty(t, r.T.Activation)
	}
	ids, err := s.cache.ZRange(t.Context(), "pantheon:rooms:"+s.db.Name(), 0, -1).Result()
	require.NoError(t, err)
	require.Len(t, ids, n-1)
	for i, id := range ids {
		require.Equal(t, fmt.Sprintf("%019d", 72+2*i), id)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := s.etcd.Get(ctx, "/pantheon/boots/"+s.db.Name()+"/", clientv3.WithPrefix())
	require.NoError(t, err)
	require.Zero(t, resp.Count)
	fmt.Printf("SOAK verified open=%d closed=%d all_released=true directory=%d leases_remaining=0\n", n-1, rotations, len(ids))
}

func (s *stores) nodes(t *testing.T, seen map[int64]record) {
	t.Helper()
	seconds, window := duration(t)
	eps := make([]endpoint, 2)
	nodes := make([]ownership.Node, 2)
	for i := range nodes {
		node, stop, err := ownership.Start(s.etcd, s.db.Name(), "roma.room.service", "blue")
		require.NoError(t, err)
		t.Cleanup(stop)
		nodes[i] = node
		eps[i] = serve(t, node, data.NewRoomMongoRepo(s.db, s.cache, node))
	}
	signal(t, "ready", eps)
	wait(t, "warm")
	s.hot(t, 4, eps, seen)
	base := resource(t, "warm", footprint{}, footprint{96 << 20, 512, 128})
	s.warm = s.sample(t, "warm", 0)
	signal(t, "measuring", true)
	for w := range seconds / window {
		phase := strconv.Itoa(w)
		wait(t, "sample"+phase)
		for _, node := range nodes {
			require.True(t, node.Valid())
		}
		s.hot(t, width(w), eps, seen)
		s.sample(t, phase, s.warm)
		extra := int64(width(w) - 4)
		resource(t, phase, base, footprint{32<<20 + extra*(1<<20), 128 + 8*extra, 48})
		signal(t, "ack"+phase, true)
	}
	wait(t, "stop")
}

func TestSoakRoma(t *testing.T) {
	t.Parallel()
	base := resource(t, "initial", footprint{}, footprint{96 << 20, 512, 128})
	s := new(stores)

	ok := t.Run("storage", func(t *testing.T) {
		seconds, window := duration(t)
		s.open(t)
		seen := make(map[int64]record)
		require.True(t, t.Run("nodes", func(t *testing.T) { s.nodes(t, seen) }))
		s.verifyEnd(t, width(seconds/window-1), seconds/10, seen)
		s.sample(t, "released", s.warm)
	})
	require.True(t, ok)
	afterDrain(t, base)
	s.sample(t, "drained", s.warm)
}
