// Package registrationtest provides an in-process bufconn etcd stub and
// registrar interceptor for test-only verification of formal service
// registration metadata.
package registrationtest

import (
	"context"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// Etcd is a minimal in-process etcd v3 gRPC test stub over bufconn.
type Etcd struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer

	mu        sync.Mutex
	clusterID uint64
	rows      map[string]*mvccpb.KeyValue
	leases    map[int64]bool
	nextLease int64
	revision  int64
}

// StartEtcd launches a bufconn-backed etcd stub bound to clusterID and stops it
// automatically when t completes.
func StartEtcd(t *testing.T, clusterID uint64) (*Etcd, gogrpc.DialOption) {
	t.Helper()
	e := &Etcd{
		clusterID: clusterID,
		rows:      make(map[string]*mvccpb.KeyValue),
		leases:    make(map[int64]bool),
	}
	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	pb.RegisterKVServer(srv, e)
	pb.RegisterLeaseServer(srv, e)
	pb.RegisterMaintenanceServer(srv, e)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	dialOpt := gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return lis.DialContext(ctx)
	})
	return e, dialOpt
}

// Row returns a copy of the stored value bytes for key if present.
func (e *Etcd) Row(key string) ([]byte, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	row, ok := e.rows[key]
	if !ok || row == nil {
		return nil, false
	}
	return slices.Clone(row.Value), true
}

func (e *Etcd) headerLocked() *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: e.clusterID, Revision: e.revision}
}

func (e *Etcd) Status(_ context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return &pb.StatusResponse{Header: e.headerLocked()}, nil
}

func (e *Etcd) LeaseGrant(_ context.Context, req *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nextLease++
	id := e.nextLease
	e.leases[id] = true
	return &pb.LeaseGrantResponse{Header: e.headerLocked(), ID: id, TTL: req.TTL}, nil
}

func (e *Etcd) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		e.mu.Lock()
		if !e.leases[req.ID] {
			e.mu.Unlock()
			return rpctypes.ErrLeaseNotFound
		}
		h := e.headerLocked()
		e.mu.Unlock()
		if err := stream.Send(&pb.LeaseKeepAliveResponse{Header: h, ID: req.ID, TTL: 15}); err != nil {
			return err
		}
	}
}

func (e *Etcd) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	resp := &pb.LeaseTimeToLiveResponse{Header: e.headerLocked(), ID: req.ID, TTL: 15}
	if req.Keys {
		for k, row := range e.rows {
			if row.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(k))
			}
		}
	}
	return resp, nil
}

func (e *Etcd) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	delete(e.leases, req.ID)
	for k, row := range e.rows {
		if row.Lease == req.ID {
			delete(e.rows, k)
		}
	}
	return &pb.LeaseRevokeResponse{Header: e.headerLocked()}, nil
}

func (e *Etcd) Range(_ context.Context, req *pb.RangeRequest) (*pb.RangeResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	resp := &pb.RangeResponse{Header: e.headerLocked()}
	if row := e.rows[string(req.Key)]; row != nil {
		resp.Kvs = []*mvccpb.KeyValue{{
			Key:            slices.Clone(row.Key),
			Value:          slices.Clone(row.Value),
			Lease:          row.Lease,
			Version:        row.Version,
			CreateRevision: row.CreateRevision,
			ModRevision:    row.ModRevision,
		}}
		resp.Count = 1
	}
	return resp, nil
}

func matchCompare(row *mvccpb.KeyValue, cmp *pb.Compare) bool {
	switch cmp.Target {
	case pb.Compare_VERSION:
		return row.GetVersion() == cmp.GetVersion()
	case pb.Compare_CREATE:
		return row.GetCreateRevision() == cmp.GetCreateRevision()
	case pb.Compare_MOD:
		return row.GetModRevision() == cmp.GetModRevision()
	case pb.Compare_LEASE:
		return row.GetLease() == cmp.GetLease()
	case pb.Compare_VALUE:
		return row != nil && string(row.Value) == string(cmp.GetValue())
	default:
		return false
	}
}

func (e *Etcd) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, cmp := range req.Compare {
		if !matchCompare(e.rows[string(cmp.Key)], cmp) {
			return &pb.TxnResponse{Header: e.headerLocked(), Succeeded: false}, nil
		}
	}
	if len(req.Success) > 0 && req.Success[0].GetRequestDeleteRange() != nil {
		e.revision++
		h := e.headerLocked()
		resp := &pb.TxnResponse{Header: h, Succeeded: true}
		for _, op := range req.Success {
			d := op.GetRequestDeleteRange()
			data := &pb.DeleteRangeResponse{Header: h}
			if _, ok := e.rows[string(d.Key)]; ok {
				delete(e.rows, string(d.Key))
				data.Deleted = 1
			}
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: data}})
		}
		return resp, nil
	}
	var puts []*pb.PutRequest
	for _, op := range req.Success {
		if p := op.GetRequestPut(); p != nil {
			if p.Lease != 0 && !e.leases[p.Lease] {
				return nil, rpctypes.ErrLeaseNotFound
			}
			puts = append(puts, p)
		}
	}
	if len(puts) > 0 {
		e.revision++
	}
	for _, p := range puts {
		row := &mvccpb.KeyValue{
			Key:            slices.Clone(p.Key),
			Value:          slices.Clone(p.Value),
			Lease:          p.Lease,
			Version:        1,
			CreateRevision: e.revision,
			ModRevision:    e.revision,
		}
		if old := e.rows[string(p.Key)]; old != nil {
			row.CreateRevision = old.CreateRevision
			row.Version = old.Version + 1
		}
		e.rows[string(p.Key)] = row
	}
	h := e.headerLocked()
	resp := &pb.TxnResponse{Header: h, Succeeded: true}
	for _, op := range req.Success {
		if op.GetRequestPut() != nil {
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{Header: h}}})
		}
	}
	return resp, nil
}

// InterceptRegistrar captures (and optionally mutates a clone of) the
// ServiceInstance before forwarding Register/Deregister to inner.
type InterceptRegistrar struct {
	inner      registry.Registrar
	mutate     func(*registry.ServiceInstance)
	mu         sync.Mutex
	registered *registry.ServiceInstance
}

// NewInterceptRegistrar wraps inner with capture and optional mutation.
func NewInterceptRegistrar(inner registry.Registrar, mutate func(*registry.ServiceInstance)) *InterceptRegistrar {
	return &InterceptRegistrar{inner: inner, mutate: mutate}
}

func (r *InterceptRegistrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	cp := *s
	cp.Metadata = maps.Clone(s.Metadata)
	cp.Endpoints = slices.Clone(s.Endpoints)
	if r.mutate != nil {
		r.mutate(&cp)
	}
	r.mu.Lock()
	r.registered = &cp
	r.mu.Unlock()
	return r.inner.Register(ctx, &cp)
}

func (r *InterceptRegistrar) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	r.mu.Lock()
	sent := r.registered
	r.mu.Unlock()
	if sent != nil {
		return r.inner.Deregister(ctx, sent)
	}
	return r.inner.Deregister(ctx, s)
}

// Registered returns the captured ServiceInstance sent to Register.
func (r *InterceptRegistrar) Registered() *registry.ServiceInstance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registered
}

// ControlDir allocates a short temporary control directory suitable for a
// registrar Unix domain socket and removes it when t completes.
func ControlDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "c")
}
