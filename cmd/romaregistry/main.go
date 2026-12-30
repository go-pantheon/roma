package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	"google.golang.org/grpc"
)

const (
	demoClusterID   = uint64(42)
	mixedClusterID  = uint64(43)
	demoEndpointOne = "192.0.2.1:2379"
	demoEndpointTwo = "192.0.2.2:2379"
	demoLeaseTTL    = int64(15)
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: roma-registry")
		return 1
	}
	if err := verifyConfigRules(); err != nil {
		_, _ = fmt.Fprintf(stderr, "config verification failed: %v\n", err)
		return 1
	}
	if err := verifyMixedClusterPreflight(); err != nil {
		_, _ = fmt.Fprintf(stderr, "preflight verification failed: %v\n", err)
		return 1
	}
	if err := verifySingleEndpointLossFailover(); err != nil {
		_, _ = fmt.Fprintf(stderr, "failover verification failed: %v\n", err)
		return 1
	}
	if err := verifyEndpointDriftFence(); err != nil {
		_, _ = fmt.Fprintf(stderr, "drift verification failed: %v\n", err)
		return 1
	}
	for _, line := range []string{
		"config: validated legacy single-endpoint and multi-endpoint cluster rules",
		"preflight: mixed cluster rejected with zero grants and zero writes",
		"failover: single endpoint loss preserved boot and registration leases and retired cleanly",
		"drift: runtime endpoint change fenced",
		"ROMA_REGISTRY_OK",
	} {
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			_, _ = fmt.Fprintf(stderr, "write stdout failed: %v\n", err)
			return 1
		}
	}
	return 0
}

func verifyConfigRules() error {
	if cfg, err := ownership.ParseRegistryConfig([]string{"127.0.0.1:2379"}, "", false); err != nil || cfg.HasClusterID {
		return errors.New("legacy single endpoint should succeed")
	}
	if _, err := ownership.ParseRegistryConfig([]string{demoEndpointOne, demoEndpointTwo}, "", false); err == nil {
		return errors.New("multi-endpoint without cluster ID should fail")
	}
	if _, err := ownership.ParseRegistryConfig([]string{demoEndpointOne}, "", true); err == nil {
		return errors.New("explicit empty cluster ID should fail")
	}
	if _, err := ownership.ParseRegistryConfig([]string{"127.0.0.1:2379"}, "42", true); err == nil {
		return errors.New("loopback endpoint with cluster ID should fail")
	}
	cfg, err := ownership.ParseRegistryConfig([]string{demoEndpointOne, demoEndpointTwo}, "42", true)
	if err != nil || !cfg.HasClusterID || cfg.ClusterID != demoClusterID || len(cfg.Endpoints) != 2 {
		return errors.New("valid multi-endpoint config should succeed")
	}
	return nil
}

func verifyMixedClusterPreflight() error {
	s1, s2 := newBackendState(), newBackendState()
	m1, err := startEtcdMember("member-1", demoClusterID, s1)
	if err != nil {
		return err
	}
	defer m1.stop()
	m2, err := startEtcdMember("member-2", mixedClusterID, s2)
	if err != nil {
		return err
	}
	defer m2.stop()

	cfg, err := ownership.ParseRegistryConfig([]string{demoEndpointOne, demoEndpointTwo}, "42", true)
	if err != nil {
		return err
	}
	client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", loopbackDialer(map[string]string{
		demoEndpointOne: m1.addr,
		demoEndpointTwo: m2.addr,
	}))
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()

	node, _, err := ownership.StartForSlot(client, "demo", "roma.player.service", "blue", "player-0")
	if !errors.Is(err, ownership.ErrFenced) || node != nil {
		return fmt.Errorf("expected ErrFenced on mixed cluster, got node=%v: %w", node, err)
	}
	if s1.snapshotCounts().grants != 0 || s2.snapshotCounts().grants != 0 ||
		s1.snapshotCounts().writes != 0 || s2.snapshotCounts().writes != 0 {
		return errors.New("mixed cluster preflight must not issue grants or writes")
	}
	return nil
}

func verifySingleEndpointLossFailover() error {
	state := newBackendState()
	m1, err := startEtcdMember("member-1", demoClusterID, state)
	if err != nil {
		return err
	}
	defer m1.stop()
	m2, err := startEtcdMember("member-2", demoClusterID, state)
	if err != nil {
		return err
	}
	defer m2.stop()

	cfg, err := ownership.ParseRegistryConfig([]string{demoEndpointOne, demoEndpointTwo}, "42", true)
	if err != nil {
		return err
	}
	client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", loopbackDialer(map[string]string{
		demoEndpointOne: m1.addr,
		demoEndpointTwo: m2.addr,
	}))
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()

	node, stopNode, err := ownership.StartForSlot(client, "demo", "roma.player.service", "blue", "player-0")
	if err != nil {
		return err
	}
	defer stopNode()

	bootRec, err := ownership.RegistrationFor(node, "demo", "roma.player.service", "blue", "player-0")
	if err != nil {
		return err
	}

	ctlParent, err := os.MkdirTemp("/tmp", "roma-reg-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(ctlParent) }()

	gate := admission.New(node)
	reg, stopReg, err := admission.NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, filepath.Join(ctlParent, "c"))
	if err != nil {
		return err
	}
	defer stopReg()

	inst := &registry.ServiceInstance{
		ID:        node.BootID(),
		Name:      "roma.player.service",
		Version:   "v1",
		Endpoints: []string{"http://127.0.0.1:8000", "http://127.0.0.1:8100", "grpc://127.0.0.1:9100"},
		Metadata: map[string]string{
			"profile":       "demo",
			"color":         "blue",
			"node":          "player-0",
			"svc":           "roma.player.service",
			"ver":           "v1",
			"pantheon.boot": node.BootID(),
			"pantheon.sid":  "1",
		},
	}
	ctx := context.Background()
	if err := reg.Register(ctx, inst); err != nil {
		return err
	}
	if err := waitUntil(4*time.Second, gate.Ready); err != nil {
		return errors.New("gate did not become ready")
	}

	bootLease := int64(bootRec.Lease)
	regLease, ok := state.secondLease(bootLease)
	if !ok {
		return errors.New("expected independent registration lease")
	}

	// Stop member 1 completely; native clientv3 failover must keep both leases alive on member 2.
	m1.stop()

	if err := waitUntil(10*time.Second, func() bool {
		return state.memberRenewals("member-2", bootLease) > 0 && state.memberRenewals("member-2", regLease) > 0
	}); err != nil {
		return errors.New("boot and registration leases did not renew on surviving endpoint")
	}
	if counts := state.snapshotCounts(); counts.grants != 2 {
		return fmt.Errorf("expected exactly 2 grants (no re-grant on failover), got %d", counts.grants)
	}
	if !node.Valid() || !gate.Ready() {
		return errors.New("node or gate lost readiness during single-endpoint failover")
	}

	if err := reg.Deregister(ctx, inst); err != nil {
		return fmt.Errorf("deregister over surviving endpoint failed: %w", err)
	}
	if err := gate.Err(); err != nil {
		return fmt.Errorf("gate recorded error on clean retire: %w", err)
	}

	instKey := "/microservices/" + inst.Name + "/" + inst.ID
	if !state.retiredCleanly(instKey, bootRec.SlotKey, bootRec.PendingKey, inst.ID) {
		return errors.New("registry state after deregister did not match expected retirement invariants")
	}
	return nil
}

func verifyEndpointDriftFence() error {
	state := newBackendState()
	m1, err := startEtcdMember("member-1", demoClusterID, state)
	if err != nil {
		return err
	}
	defer m1.stop()
	m2, err := startEtcdMember("member-2", demoClusterID, state)
	if err != nil {
		return err
	}
	defer m2.stop()

	cfg, err := ownership.ParseRegistryConfig([]string{demoEndpointOne, demoEndpointTwo}, "42", true)
	if err != nil {
		return err
	}
	client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", loopbackDialer(map[string]string{
		demoEndpointOne: m1.addr,
		demoEndpointTwo: m2.addr,
	}))
	if err != nil {
		return err
	}
	defer func() { _ = cleanup() }()

	node, stopNode, err := ownership.StartForSlot(client, "demo", "roma.room.service", "blue", "room-0")
	if err != nil {
		return err
	}
	defer stopNode()

	client.SetEndpoints(demoEndpointTwo)
	if _, err := node.Alive(context.Background(), node.BootID()); !errors.Is(err, ownership.ErrFenced) {
		return fmt.Errorf("expected ErrFenced after endpoint drift: %w", err)
	}
	return nil
}

func waitUntil(timeout time.Duration, fn func() bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("timed out")
}

func loopbackDialer(targets map[string]string) grpc.DialOption {
	var d net.Dialer
	return grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		target, ok := targets[addr]
		if !ok {
			return nil, fmt.Errorf("unexpected endpoint %q", addr)
		}
		return d.DialContext(ctx, "tcp", target)
	})
}

type backendCounts struct {
	grants int
	writes int
}

type backendState struct {
	mu            sync.Mutex
	rows          map[string]*mvccpb.KeyValue
	leases        map[int64]bool
	nextLease     int64
	revision      int64
	grants        int
	writes        int
	renewByMember map[string]map[int64]int
}

func newBackendState() *backendState {
	return &backendState{
		rows:          make(map[string]*mvccpb.KeyValue),
		leases:        make(map[int64]bool),
		renewByMember: make(map[string]map[int64]int),
	}
}

func (s *backendState) snapshotCounts() backendCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return backendCounts{grants: s.grants, writes: s.writes}
}

func (s *backendState) secondLease(bootLease int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.leases {
		if id != bootLease {
			return id, true
		}
	}
	return 0, false
}

func (s *backendState) memberRenewals(member string, lease int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewByMember[member][lease]
}

func (s *backendState) retiredCleanly(instKey, slotKey, pendingKey, bootID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.leases) != 0 {
		return false
	}
	if _, exists := s.rows[instKey]; exists {
		return false
	}
	if _, exists := s.rows[slotKey]; exists {
		return false
	}
	pending, exists := s.rows[pendingKey]
	return exists && string(pending.Value) == bootID
}

type etcdMember struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer

	name      string
	clusterID uint64
	state     *backendState
	listener  net.Listener
	addr      string
	server    *grpc.Server
	stopOnce  sync.Once
}

func startEtcdMember(name string, clusterID uint64, state *backendState) (*etcdMember, error) {
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &etcdMember{
		name:      name,
		clusterID: clusterID,
		state:     state,
		listener:  lis,
		addr:      lis.Addr().String(),
		server:    grpc.NewServer(),
	}
	pb.RegisterKVServer(m.server, m)
	pb.RegisterLeaseServer(m.server, m)
	pb.RegisterMaintenanceServer(m.server, m)
	go func() { _ = m.server.Serve(lis) }()
	return m, nil
}

func (m *etcdMember) stop() {
	m.stopOnce.Do(func() {
		m.server.Stop()
		_ = m.listener.Close()
	})
}

func (m *etcdMember) headerLocked() *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: m.clusterID, Revision: m.state.revision}
}

func (m *etcdMember) Status(_ context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	return &pb.StatusResponse{Header: m.headerLocked()}, nil
}

func (m *etcdMember) LeaseGrant(_ context.Context, req *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.state.grants++
	m.state.nextLease++
	id := m.state.nextLease
	m.state.leases[id] = true
	return &pb.LeaseGrantResponse{Header: m.headerLocked(), ID: id, TTL: req.TTL}, nil
}

func (m *etcdMember) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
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
		if err := stream.Send(&pb.LeaseKeepAliveResponse{Header: h, ID: req.ID, TTL: demoLeaseTTL}); err != nil {
			return err
		}
	}
}

func (m *etcdMember) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	if !m.state.leases[req.ID] {
		return nil, rpctypes.ErrLeaseNotFound
	}
	resp := &pb.LeaseTimeToLiveResponse{Header: m.headerLocked(), ID: req.ID, TTL: demoLeaseTTL}
	if req.Keys {
		for k, row := range m.state.rows {
			if row.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(k))
			}
		}
	}
	return resp, nil
}

func (m *etcdMember) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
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

func (m *etcdMember) Range(_ context.Context, req *pb.RangeRequest) (*pb.RangeResponse, error) {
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

func (m *etcdMember) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	for _, cmp := range req.Compare {
		if !matchCompare(m.state.rows[string(cmp.Key)], cmp) {
			return &pb.TxnResponse{Header: m.headerLocked(), Succeeded: false}, nil
		}
	}
	if len(req.Success) > 0 && req.Success[0].GetRequestDeleteRange() != nil {
		m.state.writes++
		m.state.revision++
		h := m.headerLocked()
		resp := &pb.TxnResponse{Header: h, Succeeded: true}
		for _, op := range req.Success {
			d := op.GetRequestDeleteRange()
			data := &pb.DeleteRangeResponse{Header: h}
			if _, ok := m.state.rows[string(d.Key)]; ok {
				delete(m.state.rows, string(d.Key))
				data.Deleted = 1
			}
			resp.Responses = append(resp.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: data}})
		}
		return resp, nil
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
