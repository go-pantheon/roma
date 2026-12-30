package ownership

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestParseRegistryConfig(t *testing.T) {
	t.Parallel()

	t.Run("legacy single endpoint", func(t *testing.T) {
		t.Parallel()
		cfg, err := ParseRegistryConfig([]string{"127.0.0.1:2379"}, "", false)
		require.NoError(t, err)
		require.False(t, cfg.HasClusterID)
		require.Zero(t, cfg.ClusterID)
		require.Equal(t, []string{"127.0.0.1:2379"}, cfg.Endpoints)

		for _, eps := range [][]string{nil, {}, {""}, {"   "}, {"10.0.0.1:2379", "10.0.0.2:2379"}} {
			_, err := ParseRegistryConfig(eps, "", false)
			require.Error(t, err, "endpoints=%v", eps)
		}
	})

	t.Run("cluster id validation", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"", " ", "0", "01", "042", " 42", "42 ", "+42", "-1", "abc", "18446744073709551616"} {
			_, err := ParseRegistryConfig([]string{"10.0.0.1:2379"}, bad, true)
			require.Error(t, err, "clusterID=%q", bad)
		}
		for _, tc := range []struct {
			raw  string
			want uint64
		}{
			{"1", 1},
			{"42", 42},
			{"18446744073709551615", ^uint64(0)},
		} {
			cfg, err := ParseRegistryConfig([]string{"10.0.0.1:2379"}, tc.raw, true)
			require.NoError(t, err, "clusterID=%q", tc.raw)
			require.True(t, cfg.HasClusterID)
			require.Equal(t, tc.want, cfg.ClusterID)
		}
	})

	t.Run("endpoint rules when cluster id is set", func(t *testing.T) {
		t.Parallel()
		valid := []string{
			"10.0.0.1:2379",
			"192.0.2.10:2379",
			"[2001:db8::1]:2379",
			"etcd-1.internal:2379",
			"a:1",
			"etcd0.svc.cluster.local:65535",
		}
		cfg, err := ParseRegistryConfig(valid, "42", true)
		require.NoError(t, err)
		require.Equal(t, valid, cfg.Endpoints)

		sixteen := make([]string, 16)
		for i := range sixteen {
			sixteen[i] = fmt.Sprintf("10.0.0.%d:2379", i+1)
		}
		cfg, err = ParseRegistryConfig(sixteen, "42", true)
		require.NoError(t, err)
		require.Len(t, cfg.Endpoints, 16)

		seventeen := append(slices.Clone(sixteen), "10.0.0.17:2379")
		_, err = ParseRegistryConfig(seventeen, "42", true)
		require.Error(t, err)

		_, err = ParseRegistryConfig(nil, "42", true)
		require.Error(t, err)

		_, err = ParseRegistryConfig([]string{"10.0.0.1:2379", "10.0.0.1:2379"}, "42", true)
		require.Error(t, err)

		for _, bad := range []string{
			"",
			" ",
			"127.0.0.1:2379",
			"[::1]:2379",
			"localhost:2379",
			"0.0.0.0:2379",
			"[::ffff:192.0.2.1]:2379",
			"[2001:0db8::1]:2379",
			"[fe80::1%eth0]:2379",
			"http://10.0.0.1:2379",
			"10.0.0.1",
			"10.0.0.1:0",
			"10.0.0.1:02379",
			"10.0.0.1:65536",
			"ETCD-1.internal:2379",
			"etcd-1.internal.:2379",
			"-etcd.internal:2379",
			"etcd-.internal:2379",
			"10.0.0.999:2379",
			" 10.0.0.1:2379",
		} {
			_, err := ParseRegistryConfig([]string{bad}, "42", true)
			require.Error(t, err, "endpoint=%q", bad)
		}
	})
}

func TestParseRegistryEnv(t *testing.T) {
	t.Setenv(EtcdClusterIDEnv, "")
	_, err := ParseRegistryEnv([]string{"10.0.0.1:2379"})
	require.Error(t, err)

	t.Setenv(EtcdClusterIDEnv, "042")
	_, err = ParseRegistryEnv([]string{"10.0.0.1:2379"})
	require.Error(t, err)

	t.Setenv(EtcdClusterIDEnv, "42")
	_, err = ParseRegistryEnv([]string{"127.0.0.1:2379"})
	require.Error(t, err)

	cfg, err := ParseRegistryEnv([]string{"10.0.0.1:2379", "10.0.0.2:2379"})
	require.NoError(t, err)
	require.True(t, cfg.HasClusterID)
	require.EqualValues(t, 42, cfg.ClusterID)
	require.Equal(t, []string{"10.0.0.1:2379", "10.0.0.2:2379"}, cfg.Endpoints)
}

type mockEtcdState struct {
	mu             sync.Mutex
	rows           map[string]*mvccpb.KeyValue
	leases         map[int64]bool
	nextLease      int64
	revision       int64
	grants         int
	revokes        int
	writes         int
	grantCluster   uint64
	onChallengeTxn func(ctx context.Context) error
	writesByMember map[string]int
	renewByMember  map[string]map[int64]int
}

func newMockEtcdState() *mockEtcdState {
	return &mockEtcdState{
		rows:           make(map[string]*mvccpb.KeyValue),
		leases:         make(map[int64]bool),
		writesByMember: make(map[string]int),
		renewByMember:  make(map[string]map[int64]int),
	}
}

type mockEtcdMember struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer
	pb.UnimplementedAuthServer

	name            string
	clusterID       uint64
	hangStatus      bool
	hangAuth        bool
	authHadDeadline atomic.Bool
	state           *mockEtcdState
	listener        *bufconn.Listener
	server          *grpc.Server
	stopOnce        sync.Once
}

func newMockEtcdMember(t *testing.T, name string, clusterID uint64, state *mockEtcdState) *mockEtcdMember {
	t.Helper()
	m := &mockEtcdMember{
		name:      name,
		clusterID: clusterID,
		state:     state,
		listener:  bufconn.Listen(1 << 20),
		server:    grpc.NewServer(),
	}
	pb.RegisterKVServer(m.server, m)
	pb.RegisterLeaseServer(m.server, m)
	pb.RegisterMaintenanceServer(m.server, m)
	pb.RegisterAuthServer(m.server, m)
	go func() { _ = m.server.Serve(m.listener) }()
	t.Cleanup(m.stop)
	return m
}

func (m *mockEtcdMember) Authenticate(ctx context.Context, _ *pb.AuthenticateRequest) (*pb.AuthenticateResponse, error) {
	if _, ok := ctx.Deadline(); ok {
		m.authHadDeadline.Store(true)
	}
	if m.hangAuth {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	return &pb.AuthenticateResponse{Header: m.headerLocked(), Token: "tok"}, nil
}

func (m *mockEtcdMember) stop() {
	m.stopOnce.Do(func() {
		m.server.Stop()
		_ = m.listener.Close()
	})
}

func (m *mockEtcdMember) headerLocked() *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: m.clusterID, Revision: m.state.revision}
}

func (m *mockEtcdMember) Status(ctx context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	if m.hangStatus {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	return &pb.StatusResponse{Header: m.headerLocked()}, nil
}

func (m *mockEtcdMember) LeaseGrant(_ context.Context, req *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.state.grants++
	m.state.nextLease++
	id := m.state.nextLease
	m.state.leases[id] = true
	h := m.headerLocked()
	if m.state.grantCluster != 0 {
		h.ClusterId = m.state.grantCluster
	}
	return &pb.LeaseGrantResponse{Header: h, ID: id, TTL: req.TTL}, nil
}

func (m *mockEtcdMember) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		m.state.mu.Lock()
		if !m.state.leases[req.ID] {
			m.state.mu.Unlock()
			return rpctypes.ErrLeaseNotFound
		}
		if m.state.renewByMember[m.name] == nil {
			m.state.renewByMember[m.name] = make(map[int64]int)
		}
		m.state.renewByMember[m.name][req.ID]++
		h := m.headerLocked()
		m.state.mu.Unlock()
		if err := stream.Send(&pb.LeaseKeepAliveResponse{Header: h, ID: req.ID, TTL: leaseSeconds}); err != nil {
			return err
		}
	}
}

func (m *mockEtcdMember) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	if !m.state.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	resp := &pb.LeaseTimeToLiveResponse{Header: m.headerLocked(), ID: req.ID, TTL: leaseSeconds}
	if req.Keys {
		for k, row := range m.state.rows {
			if row.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(k))
			}
		}
	}
	return resp, nil
}

func (m *mockEtcdMember) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.state.revokes++
	if !m.state.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	delete(m.state.leases, req.ID)
	for k, row := range m.state.rows {
		if row.Lease == req.ID {
			delete(m.state.rows, k)
		}
	}
	return &pb.LeaseRevokeResponse{Header: m.headerLocked()}, nil
}

func (m *mockEtcdMember) Range(_ context.Context, req *pb.RangeRequest) (*pb.RangeResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	resp := &pb.RangeResponse{Header: m.headerLocked()}
	if row := m.state.rows[string(req.Key)]; row != nil {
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

func matchOwnershipCmp(row *mvccpb.KeyValue, cmp *pb.Compare) bool {
	switch cmp.Target {
	case pb.Compare_VERSION:
		return row.GetVersion() == cmp.GetVersion()
	case pb.Compare_LEASE:
		return row.GetLease() == cmp.GetLease()
	case pb.Compare_VALUE:
		return row != nil && string(row.Value) == string(cmp.GetValue())
	case pb.Compare_CREATE:
		return row.GetCreateRevision() == cmp.GetCreateRevision()
	case pb.Compare_MOD:
		return row.GetModRevision() == cmp.GetModRevision()
	default:
		return false
	}
}

func (m *mockEtcdMember) Txn(ctx context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	var hook func(context.Context) error
	for _, op := range req.Success {
		if p := op.GetRequestPut(); p != nil && strings.HasPrefix(string(p.Key), "/pantheon/challenges/") {
			m.state.mu.Lock()
			hook = m.state.onChallengeTxn
			m.state.mu.Unlock()
			break
		}
	}
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	for _, cmp := range req.Compare {
		if !matchOwnershipCmp(m.state.rows[string(cmp.Key)], cmp) {
			return &pb.TxnResponse{Header: m.headerLocked(), Succeeded: false}, nil
		}
	}
	var puts []*pb.PutRequest
	for _, op := range req.Success {
		if p := op.GetRequestPut(); p != nil {
			if p.Lease != 0 && !m.state.leases[p.Lease] {
				return nil, rpctypes.ErrLeaseNotFound
			}
			puts = append(puts, p)
		}
	}
	if len(puts) > 0 {
		m.state.writes++
		m.state.writesByMember[m.name]++
		m.state.revision++
	}
	for _, p := range puts {
		row := &mvccpb.KeyValue{
			Key:            slices.Clone(p.Key),
			Value:          slices.Clone(p.Value),
			Lease:          p.Lease,
			Version:        1,
			CreateRevision: m.state.revision,
			ModRevision:    m.state.revision,
		}
		if old := m.state.rows[string(p.Key)]; old != nil {
			row.CreateRevision = old.CreateRevision
			row.Version = old.Version + 1
		}
		m.state.rows[string(p.Key)] = row
	}
	resp := &pb.TxnResponse{Header: m.headerLocked(), Succeeded: true}
	for _, op := range req.Success {
		switch {
		case op.GetRequestPut() != nil:
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{Header: m.headerLocked()}}})
		case op.GetRequestRange() != nil:
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: &pb.RangeResponse{Header: m.headerLocked()}}})
		}
	}
	return resp, nil
}

func dialMembers(members map[string]*mockEtcdMember) grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		m, ok := members[addr]
		if !ok {
			return nil, status.Error(codes.Unavailable, "unknown endpoint")
		}
		return m.listener.DialContext(ctx)
	})
}

func TestMultiEndpointPreflightAndFailover(t *testing.T) {
	t.Parallel()

	t.Run("mixed cluster preflight zero writes", func(t *testing.T) {
		t.Parallel()
		s1, s2 := newMockEtcdState(), newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s1)
		m2 := newMockEtcdMember(t, "b", 43, s2)
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, _, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.ErrorIs(t, err, ErrFenced)
		require.Nil(t, node)
		require.Zero(t, s1.grants)
		require.Zero(t, s2.grants)
		require.Zero(t, s1.writes)
		require.Zero(t, s2.writes)
	})

	t.Run("status timeout preflight zero writes", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s)
		m2 := newMockEtcdMember(t, "b", 42, s)
		m2.hangStatus = true
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, _, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.Error(t, err)
		require.Nil(t, node)
		require.Zero(t, s.grants)
		require.Zero(t, s.writes)
	})

	t.Run("grant cluster mismatch zero writes", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		s.grantCluster = 99
		m1 := newMockEtcdMember(t, "a", 42, s)
		m2 := newMockEtcdMember(t, "b", 42, s)
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, _, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.ErrorIs(t, err, ErrFenced)
		require.Nil(t, node)
		require.Equal(t, 1, s.grants)
		require.Zero(t, s.writes)
	})

	t.Run("unbound multi endpoint client rejected", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s)
		m2 := newMockEtcdMember(t, "b", 42, s)
		client, err := clientv3.New(clientv3.Config{
			Endpoints:       []string{"10.0.0.1:2379", "10.0.0.2:2379"},
			MaxUnaryRetries: 1,
			DialOptions: []grpc.DialOption{
				grpc.WithDisableRetry(),
				dialMembers(map[string]*mockEtcdMember{"10.0.0.1:2379": m1, "10.0.0.2:2379": m2}),
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })

		node, _, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.ErrorIs(t, err, ErrFenced)
		require.Nil(t, node)
		require.Zero(t, s.grants)
		require.Zero(t, s.writes)
	})

	t.Run("single endpoint loss native failover preserves lease", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s)
		m2 := newMockEtcdMember(t, "b", 42, s)
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stop, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.NoError(t, err)
		defer stop()

		rec, err := RegistrationFor(node, "prod", "roma.room.service", "blue", "room-0")
		require.NoError(t, err)
		require.EqualValues(t, 42, rec.Cluster)

		m1.stop()

		require.Eventually(t, func() bool {
			alive, aliveErr := node.Alive(t.Context(), node.BootID())
			if aliveErr != nil || !alive {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.renewByMember["b"][int64(rec.Lease)] > 0
		}, 10*time.Second, 100*time.Millisecond)

		s.mu.Lock()
		require.Equal(t, 1, s.grants)
		s.mu.Unlock()
		require.True(t, node.Valid())

		require.NoError(t, ReleaseBoot(node))
		s.mu.Lock()
		require.Empty(t, s.leases)
		require.NotContains(t, s.rows, rec.Key)
		s.mu.Unlock()
	})

	t.Run("endpoint drift to unplanned same cluster zero writes and immediate fence", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s)
		m2 := newMockEtcdMember(t, "b", 42, s)
		m3 := newMockEtcdMember(t, "unplanned", 42, s)
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
			"10.0.0.2:2379": m2,
			"10.0.0.3:2379": m3,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stop, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
		require.NoError(t, err)
		defer stop()

		require.Eventually(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.writes >= 2
		}, 2*time.Second, 20*time.Millisecond)

		client.SetEndpoints("10.0.0.3:2379")
		require.False(t, node.Valid())

		time.Sleep(2300 * time.Millisecond)

		_, err = node.Alive(t.Context(), node.BootID())
		require.ErrorIs(t, err, ErrFenced)
		require.ErrorIs(t, ReleaseBoot(node), ErrFenced)

		s.mu.Lock()
		require.Zero(t, s.writesByMember["unplanned"])
		require.Empty(t, s.renewByMember["unplanned"])
		s.mu.Unlock()
	})

	t.Run("auth hang bounded by dial timeout", func(t *testing.T) {
		t.Parallel()
		s := newMockEtcdState()
		m1 := newMockEtcdMember(t, "a", 42, s)
		m1.hangAuth = true
		cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379"}, ClusterID: 42, HasClusterID: true}

		started := time.Now()
		client, cleanup, err := NewRegistryClientWithConfig(cfg, "user", "pass", dialMembers(map[string]*mockEtcdMember{
			"10.0.0.1:2379": m1,
		}))
		elapsed := time.Since(started)

		require.Error(t, err)
		require.Nil(t, client)
		require.Nil(t, cleanup)
		require.True(t, m1.authHadDeadline.Load())
		require.Less(t, elapsed, 4500*time.Millisecond)
	})
}

func TestReleaseBootConcurrentDriftRace(t *testing.T) {
	t.Parallel()
	s := newMockEtcdState()
	m1 := newMockEtcdMember(t, "a", 42, s)
	m2 := newMockEtcdMember(t, "b", 42, s)
	m3 := newMockEtcdMember(t, "unplanned", 42, s)
	cfg := RegistryConfig{Endpoints: []string{"10.0.0.1:2379", "10.0.0.2:2379"}, ClusterID: 42, HasClusterID: true}
	client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "", dialMembers(map[string]*mockEtcdMember{
		"10.0.0.1:2379": m1,
		"10.0.0.2:2379": m2,
		"10.0.0.3:2379": m3,
	}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })

	probeEntered := make(chan struct{})
	driftDone := make(chan struct{})
	var enterOnce sync.Once
	var nodePtr atomic.Pointer[Node]
	s.onChallengeTxn = func(ctx context.Context) error {
		enterOnce.Do(func() { close(probeEntered) })
		<-ctx.Done()
		// ReleaseBoot has retired the boot and is waiting on <-n.done.
		// Mutate endpoints and concurrently call Valid() as n.done closes.
		client.SetEndpoints("10.0.0.3:2379")
		if np := nodePtr.Load(); np != nil {
			go func(n Node) {
				defer close(driftDone)
				for range 64 {
					_ = n.Valid()
				}
			}(*np)
		} else {
			close(driftDone)
		}
		return ctx.Err()
	}

	node, stop, err := StartForSlot(client, "prod", "roma.room.service", "blue", "room-0")
	require.NoError(t, err)
	defer stop()
	nodePtr.Store(&node)

	rec, err := RegistrationFor(node, "prod", "roma.room.service", "blue", "room-0")
	require.NoError(t, err)

	<-probeEntered
	err = ReleaseBoot(node)
	<-driftDone
	require.ErrorIs(t, err, ErrFenced)
	require.False(t, node.Valid())

	s.mu.Lock()
	require.Zero(t, s.revokes)
	require.True(t, s.leases[int64(rec.Lease)])
	require.Zero(t, s.writesByMember["unplanned"])
	s.mu.Unlock()
}

func TestRegistryClientSilencesIndependentEtcdLogger(t *testing.T) {
	t.Parallel()
	cfg := RegistryConfig{Endpoints: []string{"127.0.0.1:1"}}
	client, cleanup, err := NewRegistryClientWithConfig(cfg, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })

	require.NotNil(t, client.GetLogger())
	require.False(t, client.GetLogger().Core().Enabled(0))
	require.False(t, client.GetLogger().Core().Enabled(2))
}
