package admission

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type clusterBackend struct {
	mu               sync.Mutex
	rows             map[string]*mvccpb.KeyValue
	leases           map[int64]bool
	nextLease        int64
	revision         int64
	grants           int
	writes           int
	publishTxns      int
	losePublishReply bool
	writesByMember   map[string]int
	renewByMember    map[string]map[int64]int
}

func newClusterBackend() *clusterBackend {
	return &clusterBackend{
		rows:           make(map[string]*mvccpb.KeyValue),
		leases:         make(map[int64]bool),
		writesByMember: make(map[string]int),
		renewByMember:  make(map[string]map[int64]int),
	}
}

type clusterMember struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer

	name      string
	clusterID uint64
	backend   *clusterBackend
	listener  *bufconn.Listener
	server    *grpc.Server
	stopOnce  sync.Once
}

func newClusterMember(t *testing.T, name string, clusterID uint64, backend *clusterBackend) *clusterMember {
	t.Helper()
	m := &clusterMember{
		name:      name,
		clusterID: clusterID,
		backend:   backend,
		listener:  bufconn.Listen(1 << 20),
		server:    grpc.NewServer(),
	}
	pb.RegisterKVServer(m.server, m)
	pb.RegisterLeaseServer(m.server, m)
	pb.RegisterMaintenanceServer(m.server, m)
	go func() { _ = m.server.Serve(m.listener) }()
	t.Cleanup(m.stop)
	return m
}

func (m *clusterMember) stop() {
	m.stopOnce.Do(func() {
		m.server.Stop()
		_ = m.listener.Close()
	})
}

func (m *clusterMember) headerLocked() *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: m.clusterID, Revision: m.backend.revision}
}

func (m *clusterMember) Status(_ context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	return &pb.StatusResponse{Header: m.headerLocked()}, nil
}

func (m *clusterMember) LeaseGrant(_ context.Context, req *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	m.backend.grants++
	m.backend.nextLease++
	id := m.backend.nextLease
	m.backend.leases[id] = true
	return &pb.LeaseGrantResponse{Header: m.headerLocked(), ID: id, TTL: req.TTL}, nil
}

func (m *clusterMember) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		m.backend.mu.Lock()
		if !m.backend.leases[req.ID] {
			m.backend.mu.Unlock()
			return rpctypes.ErrLeaseNotFound
		}
		if m.backend.renewByMember[m.name] == nil {
			m.backend.renewByMember[m.name] = make(map[int64]int)
		}
		m.backend.renewByMember[m.name][req.ID]++
		h := m.headerLocked()
		m.backend.mu.Unlock()
		if err := stream.Send(&pb.LeaseKeepAliveResponse{Header: h, ID: req.ID, TTL: registrationTTL}); err != nil {
			return err
		}
	}
}

func (m *clusterMember) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	if !m.backend.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	resp := &pb.LeaseTimeToLiveResponse{Header: m.headerLocked(), ID: req.ID, TTL: registrationTTL}
	if req.Keys {
		for k, row := range m.backend.rows {
			if row.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(k))
			}
		}
	}
	return resp, nil
}

func (m *clusterMember) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	if !m.backend.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	delete(m.backend.leases, req.ID)
	for k, row := range m.backend.rows {
		if row.Lease == req.ID {
			delete(m.backend.rows, k)
		}
	}
	return &pb.LeaseRevokeResponse{Header: m.headerLocked()}, nil
}

func (m *clusterMember) Range(_ context.Context, req *pb.RangeRequest) (*pb.RangeResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	resp := &pb.RangeResponse{Header: m.headerLocked()}
	if row := m.backend.rows[string(req.Key)]; row != nil {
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

func (m *clusterMember) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	m.backend.mu.Lock()
	defer m.backend.mu.Unlock()
	if len(req.Success) == 3 && req.Success[0].GetRequestPut() != nil {
		m.backend.publishTxns++
	}
	for _, cmp := range req.Compare {
		if !matches(m.backend.rows[string(cmp.Key)], cmp) {
			return &pb.TxnResponse{Header: m.headerLocked(), Succeeded: false}, nil
		}
	}
	if len(req.Success) > 0 && req.Success[0].GetRequestDeleteRange() != nil {
		m.backend.writes++
		m.backend.writesByMember[m.name]++
		m.backend.revision++
		h := m.headerLocked()
		resp := &pb.TxnResponse{Header: h, Succeeded: true}
		for _, op := range req.Success {
			d := op.GetRequestDeleteRange()
			data := &pb.DeleteRangeResponse{Header: h}
			if _, ok := m.backend.rows[string(d.Key)]; ok {
				delete(m.backend.rows, string(d.Key))
				data.Deleted = 1
			}
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: data}})
		}
		return resp, nil
	}

	var puts []*pb.PutRequest
	for _, op := range req.Success {
		if p := op.GetRequestPut(); p != nil {
			if p.Lease != 0 && !m.backend.leases[p.Lease] {
				return nil, rpctypes.ErrLeaseNotFound
			}
			puts = append(puts, p)
		}
	}
	if len(puts) > 0 {
		m.backend.writes++
		m.backend.writesByMember[m.name]++
		m.backend.revision++
	}
	for _, p := range puts {
		row := &mvccpb.KeyValue{
			Key:            slices.Clone(p.Key),
			Value:          slices.Clone(p.Value),
			Lease:          p.Lease,
			Version:        1,
			CreateRevision: m.backend.revision,
			ModRevision:    m.backend.revision,
		}
		if old := m.backend.rows[string(p.Key)]; old != nil {
			row.CreateRevision = old.CreateRevision
			row.Version = old.Version + 1
		}
		m.backend.rows[string(p.Key)] = row
	}
	if len(puts) == 3 && m.backend.losePublishReply {
		return nil, status.Error(codes.Unavailable, "reply lost")
	}
	h := m.headerLocked()
	resp := &pb.TxnResponse{Header: h, Succeeded: true}
	for _, op := range req.Success {
		switch {
		case op.GetRequestPut() != nil:
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{Header: h}}})
		case op.GetRequestRange() != nil:
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: &pb.RangeResponse{Header: h}}})
		}
	}
	return resp, nil
}

func dialClusterMembers(members map[string]*clusterMember) grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		m, ok := members[addr]
		if !ok {
			return nil, status.Error(codes.Unavailable, "unknown endpoint")
		}
		return m.listener.DialContext(ctx)
	})
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	parent, err := os.MkdirTemp("/tmp", "roma-ctl-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	return filepath.Join(parent, "c")
}

func serviceInstanceFor(service, slot, id string) *registry.ServiceInstance {
	md := map[string]string{
		"profile":       "prod",
		"color":         "blue",
		"node":          slot,
		"svc":           service,
		"ver":           "v1",
		"pantheon.boot": id,
	}
	switch service {
	case "roma.player.service":
		md["pantheon.sid"] = "1"
	case "roma.room.service":
		md["pantheon.sid"] = "1"
		md["pantheon.shard"] = "0"
		md["pantheon.shards"] = "1"
	}
	return &registry.ServiceInstance{
		ID:        id,
		Name:      service,
		Version:   "v1",
		Endpoints: []string{"http://127.0.0.1:8000", "http://127.0.0.1:8100", "grpc://127.0.0.1:9100"},
		Metadata:  md,
	}
}

func playerServiceInstance(id string) *registry.ServiceInstance {
	return serviceInstanceFor("roma.player.service", "player-0", id)
}

func TestMultiEndpointRegistrationLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("mixed cluster rejected before grant", func(t *testing.T) {
		t.Parallel()
		b1, b2 := newClusterBackend(), newClusterBackend()
		m1 := newClusterMember(t, "a", 77, b1)
		m2 := newClusterMember(t, "b", 78, b2)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 77, HasClusterID: true}
		client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, _, err := ownership.StartForSlot(client, "prod", "roma.player.service", "blue", "player-0")
		require.ErrorIs(t, err, ownership.ErrFenced)
		require.Nil(t, node)
		require.Zero(t, b1.grants)
		require.Zero(t, b2.grants)
		require.Zero(t, b1.writes)
		require.Zero(t, b2.writes)
	})

	t.Run("single endpoint loss failover keeps both leases and retires cleanly", func(t *testing.T) {
		t.Parallel()
		b := newClusterBackend()
		m1 := newClusterMember(t, "a", 77, b)
		m2 := newClusterMember(t, "b", 77, b)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 77, HasClusterID: true}
		client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stopNode, err := ownership.StartForSlot(client, "prod", "roma.player.service", "blue", "player-0")
		require.NoError(t, err)
		defer stopNode()

		gate := New(node)
		reg, stopReg, err := NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, shortTempDir(t))
		require.NoError(t, err)
		defer stopReg()

		inst := playerServiceInstance(node.BootID())
		require.NoError(t, reg.Register(t.Context(), inst))
		require.Eventually(t, gate.Ready, 3*time.Second, 20*time.Millisecond)

		r := reg.(*registrar)
		bootLease := int64(r.boot.Lease)
		regLease := int64(r.lease)
		require.NotZero(t, bootLease)
		require.NotZero(t, regLease)
		require.NotEqual(t, bootLease, regLease)

		// Stop member 1; native clientv3 failover must route both lease renewals to member 2.
		m1.stop()

		require.Eventually(t, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.renewByMember["b"][bootLease] > 0 && b.renewByMember["b"][regLease] > 0
		}, 10*time.Second, 100*time.Millisecond)

		b.mu.Lock()
		require.Equal(t, 2, b.grants)
		b.mu.Unlock()
		require.True(t, node.Valid())
		require.True(t, gate.Ready())

		require.NoError(t, reg.Deregister(t.Context(), inst))
		require.NoError(t, gate.Err())

		b.mu.Lock()
		require.Empty(t, b.leases)
		require.NotContains(t, b.rows, r.key)
		require.NotContains(t, b.rows, r.boot.SlotKey)
		require.Contains(t, b.rows, r.boot.PendingKey)
		require.Equal(t, inst.ID, string(b.rows[r.boot.PendingKey].Value))
		b.mu.Unlock()
	})

	t.Run("lost publish reply does not blind replay", func(t *testing.T) {
		t.Parallel()
		b := newClusterBackend()
		b.losePublishReply = true
		m1 := newClusterMember(t, "a", 77, b)
		m2 := newClusterMember(t, "b", 77, b)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 77, HasClusterID: true}
		client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stopNode, err := ownership.StartForSlot(client, "prod", "roma.player.service", "blue", "player-0")
		require.NoError(t, err)
		defer stopNode()

		gate := New(node)
		reg, stopReg, err := NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, shortTempDir(t))
		require.NoError(t, err)
		defer stopReg()

		inst := playerServiceInstance(node.BootID())
		err = reg.Register(t.Context(), inst)
		require.Error(t, err)
		require.Equal(t, codes.Unavailable, status.Code(err))

		b.mu.Lock()
		require.Equal(t, 1, b.publishTxns)
		b.mu.Unlock()
	})

	t.Run("endpoint drift to unplanned same cluster fences admission with zero writes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			service string
			slot    string
		}{
			{service: "roma.player.service", slot: "player-0"},
			{service: "roma.room.service", slot: "room-0"},
			{service: "roma.broadcaster.service", slot: "broadcaster-0"},
		} {
			t.Run(tc.service, func(t *testing.T) {
				t.Parallel()
				b := newClusterBackend()
				m1 := newClusterMember(t, "a", 77, b)
				m2 := newClusterMember(t, "b", 77, b)
				m3 := newClusterMember(t, "unplanned", 77, b)
				cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 77, HasClusterID: true}
				client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
					"10.0.0.1:2379": m1,
					"10.0.0.2:2379": m2,
					"10.0.0.3:2379": m3,
				}))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, cleanup()) })

				node, stopNode, err := ownership.StartForSlot(client, "prod", tc.service, "blue", tc.slot)
				require.NoError(t, err)
				defer stopNode()

				gate := New(node)
				reg, stopReg, err := NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, shortTempDir(t))
				require.NoError(t, err)
				defer stopReg()

				inst := serviceInstanceFor(tc.service, tc.slot, node.BootID())
				require.NoError(t, reg.Register(t.Context(), inst))
				require.Eventually(t, gate.Ready, 3*time.Second, 20*time.Millisecond)

				client.SetEndpoints("10.0.0.3:2379")

				// Drift must immediately revoke admission and node validity before any background tick writes.
				require.False(t, gate.Ready())
				require.False(t, gate.enter())
				require.ErrorIs(t, gate.Err(), ownership.ErrFenced)
				require.False(t, node.Valid())

				time.Sleep(2300 * time.Millisecond)
				require.ErrorIs(t, reg.Deregister(t.Context(), inst), ownership.ErrFenced)

				b.mu.Lock()
				require.Zero(t, b.writesByMember["unplanned"])
				require.Empty(t, b.renewByMember["unplanned"])
				b.mu.Unlock()
			})
		}
	})

	t.Run("lost lease fences gate", func(t *testing.T) {
		t.Parallel()
		b := newClusterBackend()
		m1 := newClusterMember(t, "a", 77, b)
		m2 := newClusterMember(t, "b", 77, b)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 77, HasClusterID: true}
		client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stopNode, err := ownership.StartForSlot(client, "prod", "roma.player.service", "blue", "player-0")
		require.NoError(t, err)
		defer stopNode()

		gate := New(node)
		reg, stopReg, err := NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, shortTempDir(t))
		require.NoError(t, err)
		defer stopReg()

		inst := playerServiceInstance(node.BootID())
		require.NoError(t, reg.Register(t.Context(), inst))
		require.Eventually(t, gate.Ready, 3*time.Second, 20*time.Millisecond)

		r := reg.(*registrar)
		b.mu.Lock()
		delete(b.leases, int64(r.lease))
		b.mu.Unlock()

		require.Eventually(t, func() bool {
			err := gate.Err()
			return err != nil && !node.Valid()
		}, 4*time.Second, 50*time.Millisecond)
		require.ErrorIs(t, gate.Err(), ownership.ErrFenced)
		require.ErrorIs(t, gate.Err(), rpctypes.ErrLeaseNotFound)
	})
}
