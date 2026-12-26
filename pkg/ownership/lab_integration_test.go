//go:build integration && d2lab

package ownership

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type lab struct {
	mongo        *mongo.Client
	etcd         *clientv3.Client
	hosts        []string
	set, profile string
	coll         *mongo.Collection
}

func requireLab(t *testing.T) (*options.ClientOptions, string) {
	t.Helper()
	if os.Getenv("D2_LAB") != "1" {
		t.Fatal("requires the private D2_LAB=1 runner")
	}
	id := os.Getenv("D2_LAB_ID")
	endpoint := os.Getenv("D2_ETCD_ENDPOINT")
	opts := options.Client().ApplyURI(os.Getenv("D2_MONGO_URI"))
	if !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(id) || opts.ReplicaSet == nil || *opts.ReplicaSet != "d2_"+id || len(opts.Hosts) != 3 {
		t.Fatal("refusing unverified D2 lab")
	}
	for _, addr := range append(slices.Clone(opts.Hosts), endpoint) {
		if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
			t.Fatal("requires loopback lab endpoints")
		}
	}
	return opts, endpoint
}

func (l *lab) primary(t *testing.T, ctx context.Context, old string) string {
	t.Helper()
	for ctx.Err() == nil {
		var h struct {
			SetName, Primary string
			Hosts            []string
			Writable         bool `bson:"isWritablePrimary"`
		}
		err := l.mongo.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&h)
		if err == nil && h.Writable {
			slices.Sort(h.Hosts)
			if h.SetName != l.set || !slices.Equal(h.Hosts, l.hosts) || !slices.Contains(l.hosts, h.Primary) {
				t.Fatal("unexpected live replica set")
			}
			if h.Primary != old {
				return h.Primary
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no verified writable primary")
	return ""
}

func openLab(t *testing.T, ctx context.Context) *lab {
	t.Helper()
	opts, endpoint := requireLab(t)
	c, err := mongo.Connect(opts)
	if err != nil {
		t.Fatal("lab Mongo client failed")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if c.Disconnect(cleanup) != nil {
			t.Error("Mongo disconnect failed")
		}
	})
	l := &lab{mongo: c, set: *opts.ReplicaSet, hosts: slices.Clone(opts.Hosts), profile: "test-" + rand.Text()}
	slices.Sort(l.hosts)
	t.Logf("verified %s primary %s", l.set, l.primary(t, ctx, ""))
	l.etcd = labEtcd(t, endpoint)
	db := c.Database("ownership_" + rand.Text())
	existing, err := c.ListDatabaseNames(ctx, bson.M{"name": db.Name()})
	if err != nil || len(existing) != 0 {
		t.Fatal("expected unused database")
	}
	// The runner destroys the entire isolated replica set on exit.
	l.coll = db.Collection("player")
	_, err = l.coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func labEtcd(t *testing.T, endpoint string) *clientv3.Client {
	t.Helper()
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal("lab etcd client failed")
	}
	t.Cleanup(func() {
		if c.Close() != nil {
			t.Error("etcd close failed")
		}
	})
	return c
}

func (l *lab) start(t *testing.T, c *clientv3.Client) (*Store, func()) {
	t.Helper()
	n, stop, err := Start(c, l.profile, "player", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return NewStore(l.coll, "id", n), stop
}

func labKey() int64 {
	var b [8]byte
	rand.Read(b[:])
	return int64(binary.BigEndian.Uint64(b[:])>>2) + 1
}

func TestD2Ownership(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := openLab(t, ctx)
	l.probe(t, ctx)
	l.election(t, ctx)
	l.receipts(t, ctx)
	l.expire(t, ctx)
}

func (l *lab) probe(t *testing.T, ctx context.Context) {
	t.Helper()
	s, stop := l.start(t, l.etcd)
	n := s.node.(*boot)
	path := l.profile + "/player/test/" + n.id
	challenge := "/pantheon/challenges/" + path
	observer, err := l.etcd.Grant(ctx, 15)
	if err != nil {
		t.Fatal(err)
	}
	observerKey := "/pantheon/observers/" + l.profile + "/player/test/gateway/" + strconv.FormatInt(int64(observer.ID), 10)
	if _, err = l.etcd.Put(ctx, observerKey, "janus.gate.interface", clientv3.WithLease(observer.ID)); err != nil {
		t.Fatal(err)
	}

	for limit := time.Now().Add(9 * time.Second); ; {
		if time.Now().After(limit) {
			t.Fatal("no challenge consumed")
		}
		r, err := l.etcd.Get(ctx, challenge)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Kvs) == 1 && r.Kvs[0].Lease == int64(n.lease) {
			key := "/pantheon/probes/" + path + "/" + string(r.Kvs[0].Value) + "/gateway"
			if _, err = l.etcd.Put(ctx, key, n.id, clientv3.WithLease(observer.ID)); err != nil {
				t.Fatal(err)
			}
		}
		n.mu.Lock()
		p, ok := n.probes["gateway"]
		n.mu.Unlock()
		if ok && p.failingSince.IsZero() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	stop()
	if _, err = l.etcd.Revoke(ctx, observer.ID); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{challenge, n.prefix + n.id} {
		r, err := l.etcd.Get(ctx, key)
		if err != nil || len(r.Kvs) != 0 || n.Valid() {
			t.Fatal("cleanup returned before probe and lease shutdown")
		}
	}
	t.Log("Start consumed gateway challenge and shutdown removed both keys")
}

type labResult struct {
	s     *Store
	token Token
	raw   bson.Raw
	err   error
}

// Hold both cold reads at the same preimage. This forces the database to
// arbitrate both first inserts and conditional acquisitions.
type barrier struct {
	backend
	ready chan<- struct{}
	start <-chan struct{}
}

func (b barrier) write(ctx context.Context, o *operation) (bson.Raw, error) {
	b.ready <- struct{}{}
	select {
	case <-b.start:
		return b.backend.write(ctx, o)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *lab) compete(t *testing.T, ctx context.Context, id int64, create bson.M) labResult {
	t.Helper()
	ready, start := make(chan struct{}, 2), make(chan struct{})
	results := make(chan labResult, 2)
	for range 2 {
		s, _ := l.start(t, l.etcd)
		s.db = barrier{s.db, ready, start}
		go func() {
			a, raw, err := s.Acquire(ctx, id, create)
			results <- labResult{s, a, raw, err}
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case r := <-results:
			t.Fatalf("candidate did not reach CAS: %v", r.err)
		case <-ctx.Done():
			t.Fatal("barrier timeout")
		}
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	var owned *OwnedError
	if a.err != nil || !errors.As(b.err, &owned) || owned.BootID != a.token.BootID || !a.s.Valid(a.token) {
		t.Fatalf("expected one winner: %v, %v", a.err, b.err)
	}
	a.s.db = a.s.db.(barrier).backend
	return a
}

func (l *lab) election(t *testing.T, ctx context.Context) {
	t.Helper()
	id := labKey()
	a := l.compete(t, ctx, id, bson.M{"version": int64(0), "state": "initial"})
	if a.token.Epoch != 1 {
		t.Fatal("bad first epoch")
	}
	if err := a.s.Save(ctx, id, a.token, 0, bson.M{"state": "confirmed"}); err != nil {
		t.Fatal(err)
	}
	if err := a.s.Release(ctx, id, a.token, 1); err != nil {
		t.Fatal(err)
	}
	b := l.compete(t, ctx, id, nil)
	if b.token.Epoch != 2 || b.raw.Lookup("state").StringValue() != "confirmed" || b.raw.Lookup("version").Int64() != 1 {
		t.Fatal("takeover lost business state")
	}
	neighbor := id + 1
	if _, _, err := b.s.Acquire(ctx, neighbor, bson.M{"version": int64(1), "state": "neighbor"}); err != nil {
		t.Fatal(err)
	}
	old := l.primary(t, ctx, "")
	if err := l.mongo.Database("admin").RunCommand(ctx, bson.D{{Key: "replSetStepDown", Value: 60}, {Key: "secondaryCatchUpPeriodSecs", Value: 10}}).Err(); err != nil {
		t.Fatal(err)
	}
	next := l.primary(t, ctx, old)
	// Deliver already-issued Mongo requests past the local lifecycle guard.
	delayed := &operation{id: id, before: a.token, after: a.token, version: 1, receipt: rand.Text()}
	if err := delayed.snapshot(bson.M{"state": "stale"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.write(ctx, delayed); !errors.Is(err, ErrFenced) {
		t.Fatal("old write not fenced", err)
	}
	delayed.after = Token{Epoch: a.token.Epoch}
	if _, err := a.s.db.write(ctx, delayed); !errors.Is(err, ErrFenced) {
		t.Fatal("old release not fenced", err)
	}
	for key, want := range map[int64]string{id: "confirmed", neighbor: "neighbor"} {
		raw, err := b.s.db.read(ctx, key)
		if err != nil || raw.Lookup("state").StringValue() != want || raw.Lookup("version").Int64() != 1 {
			t.Fatal("post-election state changed")
		}
	}
	if err := b.s.Save(ctx, id, b.token, 1, bson.M{"state": "new"}); err != nil {
		t.Fatal("new generation failed", err)
	}
	t.Logf("two contenders per insert and takeover, election %s -> %s, stale write and release fenced at version 1, neighbor intact", old, next)
}

// Discard a real majority success at the driver boundary, without changing
// the database. Optionally partition the read path after a successful write.
type loss struct {
	backend
	writes    int
	partition bool
}

func (f *loss) write(ctx context.Context, o *operation) (bson.Raw, error) {
	f.writes++
	if _, err := f.backend.write(ctx, o); err != nil {
		return nil, err
	}
	return nil, context.DeadlineExceeded
}
func (f *loss) read(ctx context.Context, id int64) (bson.Raw, error) {
	if f.partition {
		return nil, context.DeadlineExceeded
	}
	return f.backend.read(ctx, id)
}

func (l *lab) receipts(t *testing.T, ctx context.Context) {
	t.Helper()
	s, stop := l.start(t, l.etcd)
	s = NewStore(l.coll.Database().Collection("room"), "_id", s.node)
	fault := &loss{backend: s.db}
	s.db = fault
	id := labKey()
	a, _, err := s.Acquire(ctx, id, bson.M{"version": int64(0)})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, id, a, 0, bson.M{"value": int64(32)}); err != nil {
		t.Fatal(err)
	}
	if err = s.Release(ctx, id, a, 1); err != nil {
		t.Fatal(err)
	}
	b, raw, err := s.Acquire(ctx, id, nil)
	if err != nil || b.Epoch != 2 || raw.Lookup("value").Int64() != 32 || raw.Lookup("version").Int64() != 1 || fault.writes != 4 {
		t.Fatal("positive evidence missing", err)
	}
	fault.partition = true
	s.budget = time.Second
	if err = s.Release(ctx, id, b, 1); !errors.Is(err, ErrUnknown) || s.node.Valid() || fault.writes != 5 {
		t.Fatal("unresolved release should retire without replay", err)
	}
	stop()
	next, _ := l.start(t, l.etcd)
	next = NewStore(l.coll.Database().Collection("room"), "_id", next.node)
	c, _, err := next.Acquire(ctx, id, nil)
	if err != nil || c.Epoch != 3 || c.BootID == b.BootID {
		t.Fatal("cannot recover after retirement", err)
	}
	if err = next.Save(ctx, id, c, 1, bson.M{"closed": true}); err != nil {
		t.Fatal(err)
	}
	if _, raw, err = next.Acquire(ctx, id, bson.M{"version": int64(0)}); !errors.Is(err, ErrClosed) || !raw.Lookup("closed").Boolean() {
		t.Fatal("tombstone lost")
	}
	t.Log("4 lost successes resolved in 4 writes, 5th release lost with reads blocked retired boot, recovered epoch 3 and retained tombstone")
}

type partitionLease struct{ clientv3.Lease }

func (partitionLease) KeepAliveOnce(context.Context, clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	return nil, context.DeadlineExceeded
}
func (partitionLease) Revoke(context.Context, clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	return nil, context.DeadlineExceeded
}

func (l *lab) expire(t *testing.T, ctx context.Context) {
	t.Helper()
	c := labEtcd(t, os.Getenv("D2_ETCD_ENDPOINT"))
	c.Lease = partitionLease{c.Lease}
	s, stop := l.start(t, c)
	n := s.node.(*boot)
	id := labKey()
	a, _, err := s.Acquire(ctx, id, bson.M{"version": int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := l.start(t, l.etcd)
	var owned *OwnedError
	if _, _, err = next.Acquire(ctx, id, nil); !errors.As(err, &owned) || owned.BootID != a.BootID {
		t.Fatal("live owner bypassed")
	}
	sent := time.Now()
	for limit := sent.Add(25 * time.Second); ; {
		if time.Now().After(limit) {
			t.Fatal("lease did not expire")
		}
		alive, e := next.node.Alive(ctx, a.BootID)
		if e != nil {
			t.Fatal(e)
		}
		if !alive {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	n.confirm(sent, leaseSeconds)
	if n.Valid() {
		t.Fatal("late confirmation revived expired node")
	}
	stop()
	// The old request was issued while valid. Deliver it after the cold read,
	// before Mongo changes generation. Takeover must inherit this last write.
	next.db = insertLateWrite{next.db, a}
	b, raw, err := next.Acquire(ctx, id, nil)
	if err != nil || b.Epoch != a.Epoch+1 || b.BootID == a.BootID {
		t.Fatal("expired owner retained", err)
	}
	if raw.Lookup("version").Int64() != 2 || raw.Lookup("state").StringValue() != "last" {
		t.Fatal("lost last pre-takeover write")
	}
	t.Logf("real etcd expiry in %s, delayed renew rejected, next epoch %d inherited last write", time.Since(sent).Round(time.Millisecond), b.Epoch)
}

type insertLateWrite struct {
	backend
	previous Token
}

func (f insertLateWrite) write(ctx context.Context, o *operation) (bson.Raw, error) {
	delayed := &operation{id: o.id, before: f.previous, after: f.previous, version: 1, receipt: rand.Text()}
	if err := delayed.snapshot(bson.M{"state": "last"}); err != nil {
		return nil, err
	}
	if _, err := f.backend.write(ctx, delayed); err != nil {
		return nil, err
	}
	return f.backend.write(ctx, o)
}
