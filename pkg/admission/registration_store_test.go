package admission

import (
	"context"
	"sync"
	"testing"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

// Evaluate the actual clientv3 transaction requests. Tests inspect or mutate
// the store only while all background activity is blocked in synctest.Wait.
type registryStore struct {
	pb.KVClient
	pb.LeaseClient
	clientv3.Lease
	client              *clientv3.Client
	mu                  sync.Mutex
	rows                map[string]*mvccpb.KeyValue
	leases              map[int64]bool
	renewals            map[int64]int
	revokes             map[int64]int
	next, writes, ttl   int64
	cluster             uint64
	renewErr, revokeErr error
	loseCommit          bool
	beforePublish       func()
	removals            int
}

func newRegistryStore(t *testing.T) *registryStore {
	t.Helper()
	c := clientv3.NewCtxClient(t.Context())
	store := &registryStore{client: c, cluster: 23, ttl: 15, rows: make(map[string]*mvccpb.KeyValue),
		leases: make(map[int64]bool), renewals: make(map[int64]int), revokes: make(map[int64]int)}
	c.KV, c.Lease = clientv3.NewKVFromKVClient(store, c), store
	return store
}

func (s *registryStore) locked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *registryStore) header() *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: s.cluster, Revision: s.writes}
}

func (s *registryStore) Grant(_ context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.leases[s.next] = true
	return &clientv3.LeaseGrantResponse{ResponseHeader: s.header(), ID: clientv3.LeaseID(s.next), TTL: ttl}, nil
}

func (s *registryStore) Revoke(_ context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokes[int64(id)]++
	if s.revokeErr != nil {
		return nil, s.revokeErr
	}
	if !s.leases[int64(id)] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	delete(s.leases, int64(id))
	for k, row := range s.rows {
		if row.Lease == int64(id) {
			delete(s.rows, k)
		}
	}
	return &clientv3.LeaseRevokeResponse{Header: s.header()}, nil
}

func (s *registryStore) LeaseRevoke(ctx context.Context, req *pb.LeaseRevokeRequest, _ ...grpc.CallOption) (*pb.LeaseRevokeResponse, error) {
	resp, err := s.Revoke(ctx, clientv3.LeaseID(req.ID))
	return (*pb.LeaseRevokeResponse)(resp), err
}

func (s *registryStore) KeepAliveOnce(_ context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renewErr != nil {
		return nil, s.renewErr
	}
	if !s.leases[int64(id)] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	s.renewals[int64(id)]++
	return &clientv3.LeaseKeepAliveResponse{ResponseHeader: s.header(), ID: id, TTL: 15}, nil
}

func (s *registryStore) TimeToLive(_ context.Context, id clientv3.LeaseID, opts ...clientv3.LeaseOption) (*clientv3.LeaseTimeToLiveResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.leases[int64(id)] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	res := &clientv3.LeaseTimeToLiveResponse{ResponseHeader: s.header(), ID: id, TTL: s.ttl}
	if len(opts) > 0 {
		for key, row := range s.rows {
			if row.Lease == int64(id) {
				res.Keys = append(res.Keys, []byte(key))
			}
		}
	}
	return res, nil
}

func (s *registryStore) Range(_ context.Context, req *pb.RangeRequest, _ ...grpc.CallOption) (*pb.RangeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &pb.RangeResponse{Header: s.header()}
	if row := s.rows[string(req.Key)]; row != nil {
		res.Kvs = []*mvccpb.KeyValue{row}
	}
	return res, nil
}

func matches(row *mvccpb.KeyValue, cmp *pb.Compare) bool {
	if cmp.Result != pb.Compare_EQUAL {
		panic("unexpected comparison")
	}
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
		panic("unexpected comparison target")
	}
}

func (s *registryStore) Txn(_ context.Context, req *pb.TxnRequest, _ ...grpc.CallOption) (*pb.TxnResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(req.Success) == 3 && req.Success[1].GetRequestPut() != nil && s.beforePublish != nil {
		s.beforePublish()
	}
	deleting := len(req.Success) > 0 && req.Success[0].GetRequestDeleteRange() != nil
	if deleting {
		s.removals++
	}
	for _, cmp := range req.Compare {
		if !matches(s.rows[string(cmp.Key)], cmp) {
			return s.failedTxnLocked(req), nil
		}
	}
	if deleting {
		return s.remove(req)
	}
	var puts []*pb.PutRequest
	for _, op := range req.Success {
		if p := op.GetRequestPut(); p != nil {
			if p.Lease != 0 && !s.leases[p.Lease] {
				return nil, rpctypes.ErrLeaseNotFound
			}
			puts = append(puts, p)
		} else if op.GetRequestRange() == nil {
			panic("unexpected registry mutation")
		}
	}
	if len(puts) > 0 {
		s.writes++
	}
	for _, p := range puts {
		row := &mvccpb.KeyValue{Key: p.Key, Value: p.Value, Lease: p.Lease, Version: 1, CreateRevision: s.writes, ModRevision: s.writes}
		if old := s.rows[string(p.Key)]; old != nil {
			row.CreateRevision = old.CreateRevision
			row.Version += old.Version
		}
		s.rows[string(p.Key)] = row
	}
	if len(puts) == 3 && s.loseCommit {
		return nil, context.DeadlineExceeded
	}
	res := &pb.TxnResponse{Header: s.header(), Succeeded: true}
	for range puts {
		res.Responses = append(res.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{}}})
	}
	return res, nil
}

func (s *registryStore) failedTxnLocked(req *pb.TxnRequest) *pb.TxnResponse {
	res := &pb.TxnResponse{Header: s.header()}
	if len(req.Failure) > 0 {
		res.Header.Revision = max(1, res.Header.Revision)
	}
	for _, op := range req.Failure {
		r := op.GetRequestRange()
		if r == nil || !r.CountOnly || len(r.Key) == 0 || len(r.RangeEnd) != 0 {
			panic("expected exact count-only range")
		}
		data := &pb.RangeResponse{}
		if s.rows[string(r.Key)] != nil {
			data.Count = 1
		}
		res.Responses = append(res.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: data}})
	}
	return res
}

func (s *registryStore) remove(req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.writes++
	res := &pb.TxnResponse{Header: s.header(), Succeeded: true}
	for _, op := range req.Success {
		d := op.GetRequestDeleteRange()
		if d == nil || len(d.RangeEnd) != 0 {
			panic("expected exact delete")
		}
		data := &pb.DeleteRangeResponse{}
		if _, ok := s.rows[string(d.Key)]; ok {
			delete(s.rows, string(d.Key))
			data.Deleted = 1
		}
		res.Responses = append(res.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: data}})
	}
	return res, nil
}
