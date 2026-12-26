package gate_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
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
	lease                       clientv3.LeaseID
	db                          *mongo.Database
	cache                       *redis.Client
	etcd                        *clientv3.Client
	mongoOps, ranges, txns      atomic.Int64
	mongoNet, redisNet, etcdNet sockets
}

func (s *stores) open(t *testing.T) {
	t.Helper()
	lab := os.Getenv("D2_LAB_ID")
	require.Regexp(t, `^[0-9a-f]{32}$`, lab)
	const addr = `127\.0\.0\.1:[0-9]{1,5}`
	uri := os.Getenv("D2_MONGO_URI")
	pattern := `^mongodb://(` + addr + `,){2}` + addr + regexp.QuoteMeta("/?replicaSet=d2_"+lab+"&w=majority&readConcernLevel=majority&readPreference=primary") + "$"
	require.Regexp(t, pattern, uri)
	for _, key := range []string{"D2_REDIS_ADDR", "D2_ETCD_ENDPOINT"} {
		require.Regexp(t, "^"+addr+"$", os.Getenv(key))
	}
	require.NotEmpty(t, os.Getenv("D2_REDIS_PASSWORD"))
	name := "capacity_" + strings.ToLower(rand.Text())
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.DatabaseName == name {
			s.mongoOps.Add(1)
		}
	}}
	opts := options.Client().ApplyURI(uri).SetDialer(&s.mongoNet).SetTimeout(4 * time.Second).SetMonitor(monitor)

	mc, err := mongo.Connect(opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mc.Disconnect(context.Background())) })
	s.db = mc.Database(name)
	cols, err := s.db.ListCollectionNames(t.Context(), bson.D{})
	require.NoError(t, err)
	require.Empty(t, cols)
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

func (s *stores) counts() map[string]int64 {
	pool := s.cache.PoolStats()
	return map[string]int64{
		"mongo_ops": s.mongoOps.Load(), "redis_requests": int64(pool.Hits) + int64(pool.Misses),
		"etcd_ranges": s.ranges.Load(), "etcd_txns": s.txns.Load(),
	}
}

func (s *stores) verify(t *testing.T, boot string, times []int64, activations []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ids, err := s.cache.ZRangeWithScores(ctx, "pantheon:rooms:"+s.db.Name(), 0, -1).Result()
	require.NoError(t, err)
	require.Len(t, ids, len(times))
	for i, created := range times {
		id := int64(72 + 2*i)
		require.Equal(t, redis.Z{Member: fmt.Sprintf("%019d", id)}, ids[i])
		raw, err := s.db.Collection("spaces").FindOne(ctx, bson.M{"_id": id}).Raw()
		require.NoError(t, err)
		require.True(t, ownership.ValidSavedSnapshot(raw, "_id", id))
		var r record
		require.NoError(t, bson.Unmarshal(raw, &r))
		if created == 0 {
			created = r.CreatedAt
			times[i] = created
		}
		require.Positive(t, created)
		require.Equal(t, space.State{ID: id, Kind: 4, Owner: 17, CreatedAt: created, Version: 1,
			Members: []space.Member{{UID: 17, JoinedAt: created}}}, r.State)
		require.EqualValues(t, 1, r.T.Epoch)
		require.Equal(t, boot, r.T.Boot)
		if boot == "" {
			require.Empty(t, r.T.Activation)
		} else {
			require.NotEmpty(t, r.T.Activation)
			if activations[i] == "" {
				activations[i] = r.T.Activation
			}
			require.Equal(t, activations[i], r.T.Activation)
		}
	}
	prefix := "/pantheon/boots/" + s.db.Name() + "/"
	resp, err := s.etcd.Get(ctx, prefix, clientv3.WithPrefix())
	require.NoError(t, err)
	if boot == "" {
		require.Zero(t, resp.Count)
		ttl, err := s.etcd.TimeToLive(ctx, s.lease)
		require.NoError(t, err)
		require.Negative(t, ttl.TTL)
		return
	}
	require.Len(t, resp.Kvs, 1)
	kv := resp.Kvs[0]
	require.Equal(t, prefix+"roma.room.service/blue/"+boot, string(kv.Key))
	require.Equal(t, boot, string(kv.Value))
	require.NotZero(t, kv.Lease)
	if s.lease == 0 {
		s.lease = clientv3.LeaseID(kv.Lease)
	}
	require.Equal(t, s.lease, clientv3.LeaseID(kv.Lease))
}

// Cumulative deltas from warm exclude the verifier's own database reads.
func (s *stores) measure(t *testing.T, report map[string]any) {
	t.Helper()
	start := time.Now()
	base := s.counts()
	delta := func() map[string]int64 {
		now := s.counts()
		for key, n := range base {
			now[key] -= n
		}
		now["elapsed_ns"] = time.Since(start).Nanoseconds()
		return now
	}
	done := make(chan struct{})
	samples := make(chan []map[string]int64, 1)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var rows []map[string]int64
		for {
			select {
			case <-tick.C:
				rows = append(rows, delta())
			case <-done:
				samples <- append(rows, delta())
				return
			}
		}
	}()
	defer func() {
		close(done)
		rows := <-samples
		report["read_samples"] = rows
		for k, n := range rows[len(rows)-1] {
			report["read_"+k] = n
		}
	}()
	sampleUntilStop(t, "roma")
}
