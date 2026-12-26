package admission

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type discovery struct {
	value, key string
	lease, ttl int64
}

func (d discovery) Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(d.key), Value: []byte(d.value), Lease: d.lease}}}, nil
}

func (d discovery) TimeToLive(context.Context, clientv3.LeaseID, ...clientv3.LeaseOption) (*clientv3.LeaseTimeToLiveResponse, error) {
	return &clientv3.LeaseTimeToLiveResponse{ID: 42, TTL: d.ttl}, nil
}

func TestRegistration(t *testing.T) {
	t.Parallel()
	const key = "/microservices/roma.room.service/boot"
	const value = `{"id":"boot","endpoints":["grpc://pod:8080"]}`
	for _, d := range []discovery{
		{value, key, 0, 15}, {value, key, 42, 0}, {value, key, 42, 1}, {value, key, 43, 15},
		{value, key + "-old", 42, 15}, {`{"id":"boot","endpoints":["grpc://other:8080"]}`, key, 42, 15},
	} {
		require.False(t, registered(t.Context(), d, key, []byte(value)))
	}
	require.True(t, registered(t.Context(), discovery{value, key, 42, 15}, key, []byte(value)))
}

func TestFencedBeforeRegistration(t *testing.T) {
	t.Parallel()
	n := new(testNode)
	g := New(n)
	r := &registrar{gate: g, check: func(context.Context) error { return context.DeadlineExceeded }}
	inst := &registry.ServiceInstance{Name: "room", ID: "boot", Metadata: map[string]string{"pantheon.boot": "boot"}, Endpoints: []string{"http://pod:1", "http://pod:2", "grpc://pod:3"}}
	require.ErrorIs(t, r.Register(t.Context(), inst), context.DeadlineExceeded)
	require.False(t, g.Ready())
	inst.ID = "old"
	require.ErrorIs(t, r.Register(t.Context(), inst), errUnavailable)
	g.Refresh(t.Context(), r.check)
	require.Equal(t, "unavailable", g.Status().State)
	ok := func(context.Context) error { return nil }
	g.Refresh(t.Context(), ok)
	require.True(t, g.Ready())
	g.Refresh(t.Context(), func(context.Context) error { return errCollectionChanged })
	require.False(t, n.Valid())
	g.Refresh(t.Context(), ok)
	require.Equal(t, "failed", g.Status().State)
	require.ErrorIs(t, g.Err(), errCollectionChanged)
}

func TestCollectionIdentity(t *testing.T) {
	t.Parallel()
	id := &bson.Binary{Subtype: 4, Data: make([]byte, 16)}
	id.Data[0] = 1
	specs := []mongo.CollectionSpecification{{Name: "user", Type: "collection", UUID: id}}
	first, err := identity(specs, "user")
	require.NoError(t, err)
	id.Data[0] = 2
	next, err := identity(specs, "user")
	require.NoError(t, err)
	require.NotEqual(t, first, next)
	_, err = identity(nil, "user")
	require.ErrorIs(t, err, errCollectionChanged)
	_, err = identity(specs, "spaces")
	require.ErrorIs(t, err, errCollectionChanged)
}

type badRegistry struct{ registry.Registrar }

func (badRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	return context.DeadlineExceeded
}

func TestDeregisterPreservesFailure(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	g.refresh(true, time.Now())
	g.BeginDrain()
	original := errors.New("checkpoint failed")
	g.RecordStop(original)
	g.RecordStop(errors.New("another failure"))
	r := registrar{Registrar: badRegistry{}, gate: g, cancel: func() {}}
	err := r.Deregister(t.Context(), nil)
	require.ErrorIs(t, err, original)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, "failed", g.Status().State)
}

type fakeRegistry struct {
	registry.Registrar
	saved bool
}

func (f *fakeRegistry) Register(context.Context, *registry.ServiceInstance) error {
	f.saved = true
	return nil
}
func (f *fakeRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	f.saved = false
	return nil
}

func TestRegistrarLifecycle(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &registry.ServiceInstance{Name: "room", ID: "boot", Metadata: map[string]string{"pantheon.boot": "boot"}, Endpoints: []string{"http://pod:1", "http://pod:2", "grpc://pod:3"}}
	raw, err := json.Marshal(s)
	require.NoError(t, err)
	rr := new(fakeRegistry)
	r := &registrar{Registrar: rr, gate: g, check: func(context.Context) error { return nil }, client: discovery{string(raw), "/microservices/room/boot", 42, 15}, ctx: ctx, cancel: cancel}
	for _, bad := range []string{"", "grpc://pod:0", "grpc://0.0.0.0:1", "http://pod:3", "grpc://pod:2"} {
		s.Endpoints[2] = bad
		require.Error(t, r.Register(ctx, s))
		require.False(t, g.Ready())
		require.False(t, rr.saved)
	}
	s.Endpoints[2] = "grpc://pod:3"
	require.NoError(t, r.Register(ctx, s))
	require.True(t, rr.saved)
	require.Eventually(t, g.Ready, time.Second, time.Millisecond)
	g.BeginDrain()
	require.NoError(t, r.Deregister(t.Context(), s))
	require.False(t, rr.saved)
	require.False(t, g.Ready())
}
