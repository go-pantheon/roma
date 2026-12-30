package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

type stubSnapshotSource struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
}

func (s *stubSnapshotSource) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	s.mu.Lock()
	s.calls++
	fn := s.fn
	s.mu.Unlock()
	if fn == nil {
		return &clientv3.GetResponse{}, nil
	}
	return fn(ctx, key, opts...)
}

func (s *stubSnapshotSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubSnapshotSource) setFn(fn func(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fn = fn
}

func makeGateInstance(boot, prof, color, node, ip string, basePort int) *registry.ServiceInstance {
	return &registry.ServiceInstance{
		ID:      boot,
		Name:    gateServiceName,
		Version: "v0.0.1",
		Metadata: map[string]string{
			profile.ServiceKey:  gateServiceName,
			profile.VersionKey:  "v0.0.1",
			profile.ProfileKey:  prof,
			profile.ColorKey:    color,
			profile.NodeKey:     node,
			gateBootMetadataKey: boot,
		},
		Endpoints: []string{
			fmt.Sprintf("http://%s:%d", ip, basePort),
			fmt.Sprintf("http://%s:%d", ip, basePort+1),
			fmt.Sprintf("grpc://%s:%d", ip, basePort+2),
			fmt.Sprintf("tcp://%s:%d", ip, basePort+3),
			fmt.Sprintf("ws://%s:%d/ws", ip, basePort+4),
			fmt.Sprintf("kcp://%s:%d", ip, basePort+5),
		},
	}
}

func makeGateKV(t *testing.T, inst *registry.ServiceInstance, lease int64) *mvccpb.KeyValue {
	t.Helper()
	raw, err := json.Marshal(inst)
	require.NoError(t, err)
	return &mvccpb.KeyValue{
		Key:   []byte(gateDiscoveryPrefix + inst.ID),
		Value: raw,
		Lease: lease,
	}
}

type trackedConn struct {
	net.Conn
	onClose func()
	once    sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.Conn.Close()
}

type bufGateServer struct {
	gatev1.UnimplementedPushServiceServer
	lis      *bufconn.Listener
	srv      *grpc.Server
	mu       sync.Mutex
	pushed   bool
	trailer  metadata.MD
	rpcErr   error
	blockCh  <-chan struct{}
	received []string
	calls    atomic.Int32
}

func newBufGateServer(t *testing.T, pushed bool, trailer metadata.MD) *bufGateServer {
	t.Helper()
	g := &bufGateServer{
		lis:     bufconn.Listen(1 << 20),
		srv:     grpc.NewServer(),
		pushed:  pushed,
		trailer: trailer,
	}
	gatev1.RegisterPushServiceServer(g.srv, g)
	done := make(chan error, 1)
	go func() { done <- g.srv.Serve(g.lis) }()
	t.Cleanup(func() {
		g.srv.Stop()
		require.NoError(t, <-done)
	})
	return g
}

func (g *bufGateServer) Push(ctx context.Context, req *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	g.calls.Add(1)
	g.mu.Lock()
	block := g.blockCh
	pushed := g.pushed
	trailer := g.trailer.Copy()
	rpcErr := g.rpcErr
	g.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	g.mu.Lock()
	g.received = append(g.received, string(req.GetBody().GetData()))
	g.mu.Unlock()

	if trailer != nil {
		_ = grpc.SetTrailer(ctx, trailer)
	}
	if rpcErr != nil {
		return nil, rpcErr
	}
	return &gatev1.PushResponse{Pushed: pushed}, nil
}

func (g *bufGateServer) messages() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, len(g.received))
	copy(out, g.received)
	return out
}

func announcementBody(text string) *v1.PushBody {
	return &v1.PushBody{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: []byte(text),
	}
}

func TestNewDiscoveryGateDispatcherValidation(t *testing.T) {
	t.Parallel()

	src := &stubSnapshotSource{}
	var typedNil *clientv3.Client

	for _, tc := range []struct {
		name     string
		src      GateSnapshotSource
		prof     string
		color    string
		multiSID bool
		sid      int64
	}{
		{"nil source", nil, "DEV", "blue", false, 1},
		{"typed nil etcd client", typedNil, "DEV", "blue", false, 1},
		{"empty profile", src, "", "blue", false, 1},
		{"whitespace profile", src, " DEV ", "blue", false, 1},
		{"leading dash profile", src, "-DEV", "blue", false, 1},
		{"slash profile", src, "DEV/1", "blue", false, 1},
		{"overlong profile", src, strings.Repeat("A", 65), "blue", false, 1},
		{"empty color", src, "DEV", "", false, 1},
		{"invalid color", src, "DEV", "Blue", false, 1},
		{"negative sid single", src, "DEV", "blue", false, -1},
		{"zero sid multi", src, "DEV", "blue", true, 0},
		{"negative sid multi", src, "DEV", "blue", true, -7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, cleanup, err := NewDiscoveryGateDispatcher(tc.src, tc.prof, tc.color, tc.multiSID, tc.sid)
			require.Error(t, err)
			require.Nil(t, d)
			require.Nil(t, cleanup)
		})
	}

	d, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	require.True(t, d.Enabled())
	cleanup()
	cleanup() // idempotent
}

func TestGateDiscoverySnapshotValidationAndOrdering(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	bootB := strings.Repeat("B", 26)
	bootC := strings.Repeat("C", 26)
	bootD := strings.Repeat("D", 26)

	// Valid mixed snapshot: target blue gates out-of-order + non-matching valid color/profile noise -> sorted by boot ascending.
	src := &stubSnapshotSource{
		fn: func(_ context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			require.Equal(t, gateDiscoveryPrefix, key)
			require.NotEmpty(t, opts)
			return &clientv3.GetResponse{
				Kvs: []*mvccpb.KeyValue{
					makeGateKV(t, makeGateInstance(bootC, "DEV", "blue", "gate-c", "10.0.0.3", 8100), 10),
					makeGateKV(t, makeGateInstance(bootD, "DEV", "green", "gate-d", "10.0.0.4", 8100), 10),
					makeGateKV(t, makeGateInstance(bootB, "PROD", "blue", "gate-b-prod", "10.0.0.2", 8100), 10),
					makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "127.0.0.1", 19100), 10),
				},
			}, nil
		},
	}
	disc := &gateDiscovery{src: src, profile: "DEV", color: "blue", timeout: time.Second}
	gates, err := disc.snapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, []discoveredGate{
		{boot: bootA, node: "gate-a", grpcAddr: "127.0.0.1:19102"},
		{boot: bootC, node: "gate-c", grpcAddr: "10.0.0.3:8102"},
	}, gates)

	// Exact 16 matched gates allowed; 17 rejected.
	makeN := func(n int) []*mvccpb.KeyValue {
		kvs := make([]*mvccpb.KeyValue, 0, n)
		for i := range n {
			boot := fmt.Sprintf("%s%c", strings.Repeat("A", 25), 'A'+rune(i))
			inst := makeGateInstance(boot, "DEV", "blue", fmt.Sprintf("gate-%d", i), fmt.Sprintf("10.0.0.%d", i+1), 8100)
			kvs = append(kvs, makeGateKV(t, inst, 10))
		}
		return kvs
	}
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: makeN(downlink.MaxGates)}, nil
	})
	gates16, err := disc.snapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, gates16, downlink.MaxGates)

	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: makeN(downlink.MaxGates + 1)}, nil
	})
	_, err = disc.snapshot(t.Context())
	require.ErrorIs(t, err, ErrDiscoverySnapshot)

	// Strict rejection matrix: nil resp, paginated, empty, corrupt JSON, unknown field, trailing bytes,
	// lease<=0, bad key, identity/metadata mismatch, bad endpoints, duplicates.
	badCases := []struct {
		name string
		resp *clientv3.GetResponse
		err  error
	}{
		{"nil response", nil, nil},
		{"paginated More=true", &clientv3.GetResponse{More: true, Kvs: []*mvccpb.KeyValue{makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 10)}}, nil},
		{"source error", nil, errors.New("etcd down")},
		{"empty kvs", &clientv3.GetResponse{}, nil},
		{"only other color", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, makeGateInstance(bootA, "DEV", "green", "gate-a", "10.0.0.1", 8100), 10)}}, nil},
		{"nil kv", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{nil}}, nil},
		{"zero lease", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 0)}}, nil},
		{"negative lease", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), -1)}}, nil},
		{"bad key boot", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(gateDiscoveryPrefix + "short"), Value: []byte("{}"), Lease: 1}}}, nil},
		{"extra key segment", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(gateDiscoveryPrefix + bootA + "/extra"), Value: []byte("{}"), Lease: 1}}}, nil},
		{"corrupt json", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(gateDiscoveryPrefix + bootA), Value: []byte("{"), Lease: 1}}}, nil},
		{"unknown json field", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(gateDiscoveryPrefix + bootA), Value: []byte(`{"id":"` + bootA + `","extra":1}`), Lease: 1}}}, nil},
		{"case-folded top-level field ID", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"ID":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":["http://10.0.0.1:8100","http://10.0.0.1:8101","grpc://10.0.0.1:8102","tcp://10.0.0.1:8103","ws://10.0.0.1:8104/ws","kcp://10.0.0.1:8105"]}`),
			Lease: 1,
		}}}, nil},
		{"case-folded top-level field Metadata", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"id":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","Metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":["http://10.0.0.1:8100","http://10.0.0.1:8101","grpc://10.0.0.1:8102","tcp://10.0.0.1:8103","ws://10.0.0.1:8104/ws","kcp://10.0.0.1:8105"]}`),
			Lease: 1,
		}}}, nil},
		{"duplicate top-level json key", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"id":"` + bootB + `","id":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":["http://10.0.0.1:8100","http://10.0.0.1:8101","grpc://10.0.0.1:8102","tcp://10.0.0.1:8103","ws://10.0.0.1:8104/ws","kcp://10.0.0.1:8105"]}`),
			Lease: 1,
		}}}, nil},
		{"duplicate metadata json key", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"id":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","color":"green","color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":["http://10.0.0.1:8100","http://10.0.0.1:8101","grpc://10.0.0.1:8102","tcp://10.0.0.1:8103","ws://10.0.0.1:8104/ws","kcp://10.0.0.1:8105"]}`),
			Lease: 1,
		}}}, nil},
		{"case-confused metadata key", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"id":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","Color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":["http://10.0.0.1:8100","http://10.0.0.1:8101","grpc://10.0.0.1:8102","tcp://10.0.0.1:8103","ws://10.0.0.1:8104/ws","kcp://10.0.0.1:8105"]}`),
			Lease: 1,
		}}}, nil},
		{"null endpoints json", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{
			Key:   []byte(gateDiscoveryPrefix + bootA),
			Value: []byte(`{"id":"` + bootA + `","name":"janus.gate.interface","version":"v0.0.1","metadata":{"svc":"janus.gate.interface","ver":"v0.0.1","profile":"DEV","color":"blue","node":"gate-a","pantheon.boot":"` + bootA + `"},"endpoints":null}`),
			Lease: 1,
		}}}, nil},
		{"invalid deploymentID node leading dash", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "-gate-a", "10.0.0.1", 8100), 1),
		}}, nil},
		{"invalid deploymentID node control char", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate\ta", "10.0.0.1", 8100), 1),
		}}, nil},
		{"invalid deploymentID version space", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			func() *mvccpb.KeyValue {
				inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
				inst.Version = "v0.0.1 beta"
				inst.Metadata[profile.VersionKey] = inst.Version
				return makeGateKV(t, inst, 1)
			}(),
		}}, nil},
		{"invalid deploymentID profile non-matching bad row not swallowed", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 1),
			makeGateKV(t, makeGateInstance(bootB, "-BAD", "green", "gate-b", "10.0.0.2", 8100), 1),
		}}, nil},
		{"trailing json", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{{Key: []byte(gateDiscoveryPrefix + bootA), Value: append(makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 1).Value, []byte(" {}")...), Lease: 1}}}, nil},
		{"id mismatch", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			kv := makeGateKV(t, inst, 1)
			kv.Key = []byte(gateDiscoveryPrefix + bootB)
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kv}}
		}(), nil},
		{"extra metadata key", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Metadata["pantheon.sid"] = "1"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"missing metadata key", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			delete(inst.Metadata, profile.NodeKey)
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"5 endpoints", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints = inst.Endpoints[:5]
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"ws wrong path", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[4] = "ws://10.0.0.1:8104/socket"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"grpc query param", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "grpc://10.0.0.1:8102?x=1"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"grpc trailing question mark", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "grpc://10.0.0.1:8102?"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"ws percent-escaped path", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[4] = "ws://10.0.0.1:8104/%77s"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"ws trailing question mark", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[4] = "ws://10.0.0.1:8104/ws?"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"http trailing question mark", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[0] = "http://10.0.0.1:8100?"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"grpc trailing hash", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "grpc://10.0.0.1:8102#"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"grpc trailing slash", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "grpc://10.0.0.1:8102/"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"grpc uppercase scheme", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "GRPC://10.0.0.1:8102"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"mixed host ip", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[2] = "grpc://10.0.0.2:8102"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"duplicate port", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100)
			inst.Endpoints[1] = "http://10.0.0.1:8100"
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"ipv6 endpoint", func() *clientv3.GetResponse {
			inst := makeGateInstance(bootA, "DEV", "blue", "gate-a", "[::1]", 8100)
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{makeGateKV(t, inst, 1)}}
		}(), nil},
		{"duplicate node", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 1),
			makeGateKV(t, makeGateInstance(bootB, "DEV", "blue", "gate-a", "10.0.0.2", 8100), 1),
		}}, nil},
		{"duplicate grpc addr", &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{
			makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 1),
			makeGateKV(t, makeGateInstance(bootB, "DEV", "blue", "gate-b", "10.0.0.1", 8100), 1),
		}}, nil},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			localSrc := &stubSnapshotSource{
				fn: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
					return tc.resp, tc.err
				},
			}
			localDisc := &gateDiscovery{src: localSrc, profile: "DEV", color: "blue", timeout: time.Second}
			_, err := localDisc.snapshot(t.Context())
			require.ErrorIs(t, err, ErrDiscoverySnapshot)
		})
	}
}

func TestDiscoveryLifecyclePerBatchCloseAndNoStall(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	bootB := strings.Repeat("B", 26)
	bootC := strings.Repeat("C", 26)
	bootD := strings.Repeat("D", 26)
	bootNoise := strings.Repeat("Z", 26)

	gateA := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	gateB := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	gateSlow := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	slowBlock := make(chan struct{})
	t.Cleanup(func() { close(slowBlock) })
	gateSlow.blockCh = slowBlock

	const (
		addrA    = "127.0.0.1:19102"
		addrB    = "127.0.0.1:19202"
		addrD    = "127.0.0.1:19402"
		addrSlow = "127.0.0.1:19502"
	)

	var openConns atomic.Int32
	var totalConns atomic.Int32
	dialer := grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
		var lis *bufconn.Listener
		switch target {
		case addrA:
			lis = gateA.lis
		case addrB:
			lis = gateB.lis
		case addrSlow:
			lis = gateSlow.lis
		case addrD:
			return nil, errors.New("connection refused")
		default:
			return nil, fmt.Errorf("unexpected target %s", target)
		}
		conn, err := lis.DialContext(ctx)
		if err != nil {
			return nil, err
		}
		openConns.Add(1)
		totalConns.Add(1)
		return &trackedConn{
			Conn:    conn,
			onClose: func() { openConns.Add(-1) },
		}, nil
	})

	noiseKV := makeGateKV(t, makeGateInstance(bootNoise, "DEV", "green", "gate-noise", "127.0.0.1", 19900), 99)
	kvA := makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "127.0.0.1", 19100), 10)
	kvB := makeGateKV(t, makeGateInstance(bootB, "DEV", "blue", "gate-b", "127.0.0.1", 19200), 10)
	kvAPrime := makeGateKV(t, makeGateInstance(bootC, "DEV", "blue", "gate-c", "127.0.0.1", 19100), 11) // same addr as A, new boot C
	kvD := makeGateKV(t, makeGateInstance(bootD, "DEV", "blue", "gate-d", "127.0.0.1", 19400), 12)
	kvSlow := makeGateKV(t, makeGateInstance(strings.Repeat("E", 26), "DEV", "blue", "gate-e", "127.0.0.1", 19500), 13)

	src := &stubSnapshotSource{}
	disp, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	disp.SetDialOptions(dialer)
	disp.SetTimeout(120 * time.Millisecond)

	// Round 1: A only -> [queued]
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA, noiseKV}}, nil
	})
	rep, err := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现1"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.Zero(t, openConns.Load())

	// Round 2: A+B (returned in reverse order B,A -> sorted A,B) -> [queued, queued]
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvB, noiseKV, kvA}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现2"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusQueued}, rep.Results)
	require.Zero(t, openConns.Load())

	// Round 3: B only -> [queued], A does not receive
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvB, noiseKV}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现3"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.Zero(t, openConns.Load())

	// Round 4: Empty target set (only green noise) -> ErrDiscoverySnapshot, empty report
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{noiseKV}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现4"))
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
	require.Empty(t, rep.Results)

	// Round 5: A' (boot C, same addr as A) + D (unreachable) -> [queued, unknown]
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvD, kvAPrime, noiseKV}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现5"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, rep.Results)
	require.False(t, rep.AllAccepted())
	require.Zero(t, openConns.Load())

	// Round 6: Discovery failure -> ErrDiscoverySnapshot, empty report
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return nil, errors.New("etcd unavailable")
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现6"))
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
	require.Empty(t, rep.Results)

	// Round 7: Recover to A' -> [queued]
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvAPrime, noiseKV}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("发现7"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.Zero(t, openConns.Load())

	require.Equal(t, []string{"发现1", "发现2", "发现5", "发现7"}, gateA.messages())
	require.Equal(t, []string{"发现2", "发现3"}, gateB.messages())
	require.Equal(t, 7, src.callCount())
	require.GreaterOrEqual(t, totalConns.Load(), int32(6))

	// Healthy gate receives immediately even when sibling gate stalls until per-gate timeout.
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvAPrime, kvSlow}}, nil
	})
	beforeA := gateA.calls.Load()
	doneBatch := make(chan downlink.Report, 1)
	go func() {
		r, bErr := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("并发不阻塞"))
		if bErr == nil {
			doneBatch <- r
		}
	}()
	require.Eventually(t, func() bool {
		return gateA.calls.Load() == beforeA+1
	}, 60*time.Millisecond, 2*time.Millisecond)
	select {
	case rep = <-doneBatch:
		require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, rep.Results)
	case <-time.After(2 * time.Second):
		t.Fatal("stalled gate batch did not complete within timeout")
	}
	require.Zero(t, openConns.Load())

	// All-empty gates return [empty] (accepted), distinct from empty discovery set error.
	gateEmpty := newBufGateServer(t, false, metadata.Pairs(downlink.TrailerQueued, "0", downlink.TrailerFailed, "0"))
	dispEmpty, cleanupEmpty, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanupEmpty)
	dispEmpty.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return gateEmpty.lis.DialContext(ctx)
	}))
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvAPrime}}, nil
	})
	rep, err = dispEmpty.BroadcastWithError(t.Context(), "blue", 1, announcementBody("空在线"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusEmpty}, rep.Results)
	require.True(t, rep.AllAccepted())
}

func TestDiscoveryDomainGuardsCancellationAndConcurrency(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	kvA := makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "127.0.0.1", 19100), 10)
	gateA := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))

	src := &stubSnapshotSource{
		fn: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA}}, nil
		},
	}

	// Multi-SID dispatcher enforces color AND sid == 7 before calling etcd.
	dispMulti, cleanupMulti, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", true, 7)
	require.NoError(t, err)
	t.Cleanup(cleanupMulti)
	dispMulti.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return gateA.lis.DialContext(ctx)
	}))

	_, err = dispMulti.BroadcastWithError(t.Context(), "green", 7, announcementBody("bad-color"))
	require.ErrorIs(t, err, ErrDiscoveryDomainMismatch)
	_, err = dispMulti.BroadcastWithError(t.Context(), "blue", 1, announcementBody("wrong-sid"))
	require.ErrorIs(t, err, ErrDiscoveryDomainMismatch)
	_, err = dispMulti.BroadcastWithError(t.Context(), "blue", 0, announcementBody("zero-sid"))
	require.ErrorIs(t, err, ErrDiscoveryDomainMismatch)
	require.Zero(t, src.callCount())

	rep, err := dispMulti.BroadcastWithError(t.Context(), "blue", 7, announcementBody("ok-sid-7"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.Equal(t, 1, src.callCount())

	// Single-server dispatcher enforces color & positive sid, allows any positive sid (e.g. sid=7 on sid=1).
	dispSingle, cleanupSingle, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanupSingle)
	dispSingle.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return gateA.lis.DialContext(ctx)
	}))
	rep, err = dispSingle.BroadcastWithError(t.Context(), "blue", 7, announcementBody("single-sid-7"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)

	// Pre-canceled context does not call etcd.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	beforeCalls := src.callCount()
	_, err = dispSingle.BroadcastWithError(canceledCtx, "blue", 1, announcementBody("canceled"))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, beforeCalls, src.callCount())

	// Internal snapshot timeout maps to ErrDiscoverySnapshot while parent ctx is still alive.
	slowSrc := &stubSnapshotSource{
		fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	dispTimeout, cleanupTimeout, err := NewDiscoveryGateDispatcher(slowSrc, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanupTimeout)
	dispTimeout.SetDiscoveryTimeout(30 * time.Millisecond)
	_, err = dispTimeout.BroadcastWithError(t.Context(), "blue", 1, announcementBody("snap-timeout"))
	require.ErrorIs(t, err, ErrDiscoverySnapshot)

	// Even if Get returns a valid response AFTER readCtx has expired, snapshot must reject without dialing any gate.
	var dialedAfterTimeout atomic.Int32
	lateSuccessSrc := &stubSnapshotSource{
		fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			<-ctx.Done()
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA}}, nil
		},
	}
	dispLate, cleanupLate, err := NewDiscoveryGateDispatcher(lateSuccessSrc, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanupLate)
	dispLate.SetDiscoveryTimeout(25 * time.Millisecond)
	dispLate.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		dialedAfterTimeout.Add(1)
		return gateA.lis.DialContext(ctx)
	}))
	repLate, err := dispLate.BroadcastWithError(t.Context(), "blue", 1, announcementBody("late-ok-after-read-timeout"))
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, repLate.Results)
	require.Zero(t, dialedAfterTimeout.Load())

	// If parent ctx is canceled during Get and Get still returns a valid response, propagate context.Canceled with zero dials.
	parentCtx, parentCancel := context.WithCancel(t.Context())
	cancelDuringGetSrc := &stubSnapshotSource{
		fn: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			parentCancel()
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA}}, nil
		},
	}
	dispParentCancel, cleanupParentCancel, err := NewDiscoveryGateDispatcher(cancelDuringGetSrc, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanupParentCancel)
	dispParentCancel.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		dialedAfterTimeout.Add(1)
		return gateA.lis.DialContext(ctx)
	}))
	repCanceled, err := dispParentCancel.BroadcastWithError(parentCtx, "blue", 1, announcementBody("parent-canceled-ok-get"))
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrDiscoverySnapshot)
	require.Empty(t, repCanceled.Results)
	require.Zero(t, dialedAfterTimeout.Load())

	// Concurrent batches are race-free.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, bErr := dispSingle.BroadcastWithError(t.Context(), "blue", 1, announcementBody("concurrent"))
			if bErr != nil {
				errs <- bErr
				return
			}
			if !r.AllAccepted() {
				errs <- fmt.Errorf("unexpected report %v", r.Results)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for bErr := range errs {
		require.NoError(t, bErr)
	}

	// After cleanup, dispatcher rejects further batches without calling etcd.
	cleanupSingle()
	beforeAfterClose := src.callCount()
	_, err = dispSingle.BroadcastWithError(t.Context(), "blue", 1, announcementBody("after-close"))
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
	require.Equal(t, beforeAfterClose, src.callCount())
}

func TestDiscoveryNonCanonicalEndpointAndMixedBadRecordZeroDelivery(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	bootB := strings.Repeat("B", 26)

	gateA := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	goodKV := makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "127.0.0.1", 19100), 10)

	var dialCalls atomic.Int32
	src := &stubSnapshotSource{}
	disp, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	disp.SetDialOptions(grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
		dialCalls.Add(1)
		if target != "127.0.0.1:19102" {
			return nil, fmt.Errorf("unexpected target %s", target)
		}
		return gateA.lis.DialContext(ctx)
	}))

	makeBadEndpointKV := func(boot, node string, basePort, idx int, badEndpoint string) *mvccpb.KeyValue {
		inst := makeGateInstance(boot, "DEV", "blue", node, "127.0.0.1", basePort)
		inst.Endpoints[idx] = badEndpoint
		return makeGateKV(t, inst, 10)
	}

	// Non-canonical single-record snapshots must be rejected with zero dials and zero RPCs.
	soloBad := []struct {
		name string
		kv   *mvccpb.KeyValue
	}{
		{"grpc_trailing_qmark", makeBadEndpointKV(bootA, "gate-a", 19100, 2, "grpc://127.0.0.1:19102?")},
		{"grpc_query", makeBadEndpointKV(bootA, "gate-a", 19100, 2, "grpc://127.0.0.1:19102?x=1")},
		{"ws_escaped_path", makeBadEndpointKV(bootA, "gate-a", 19100, 4, "ws://127.0.0.1:19104/%77s")},
		{"ws_trailing_qmark", makeBadEndpointKV(bootA, "gate-a", 19100, 4, "ws://127.0.0.1:19104/ws?")},
		{"http_trailing_qmark", makeBadEndpointKV(bootA, "gate-a", 19100, 0, "http://127.0.0.1:19100?")},
		{"grpc_trailing_hash", makeBadEndpointKV(bootA, "gate-a", 19100, 2, "grpc://127.0.0.1:19102#")},
	}
	for _, tc := range soloBad {
		src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{tc.kv}}, nil
		})
		rep, err := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("solo-"+tc.name))
		require.ErrorIs(t, err, ErrDiscoverySnapshot, tc.name)
		require.Empty(t, rep.Results, tc.name)
	}
	require.Zero(t, dialCalls.Load())
	require.Zero(t, gateA.calls.Load())

	// Mixing a healthy gate with a bad record in BOTH orders must fail the entire batch with zero delivery to gateA.
	mixedBad := []struct {
		name  string
		badKV *mvccpb.KeyValue
	}{
		{"non_canonical_grpc_qmark", makeBadEndpointKV(bootB, "gate-b", 19200, 2, "grpc://127.0.0.1:19202?")},
		{"non_canonical_ws_escaped", makeBadEndpointKV(bootB, "gate-b", 19200, 4, "ws://127.0.0.1:19204/%77s")},
		{"corrupt_json_row", &mvccpb.KeyValue{Key: []byte(gateDiscoveryPrefix + bootB), Value: []byte("{"), Lease: 10}},
	}
	for _, tc := range mixedBad {
		for _, order := range []struct {
			label string
			kvs   []*mvccpb.KeyValue
		}{
			{"good_then_bad", []*mvccpb.KeyValue{goodKV, tc.badKV}},
			{"bad_then_good", []*mvccpb.KeyValue{tc.badKV, goodKV}},
		} {
			src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				return &clientv3.GetResponse{Kvs: order.kvs}, nil
			})
			rep, err := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody(tc.name+"-"+order.label))
			require.ErrorIs(t, err, ErrDiscoverySnapshot, tc.name+"/"+order.label)
			require.Empty(t, rep.Results, tc.name+"/"+order.label)
		}
	}
	require.Zero(t, dialCalls.Load())
	require.Zero(t, gateA.calls.Load())

	// Canonical snapshot still delivers cleanly once bad rows are absent.
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{goodKV}}, nil
	})
	rep, err := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("canonical-ok"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.EqualValues(t, 1, gateA.calls.Load())
}

//nolint:paralleltest // modifies process environment via t.Setenv.
func TestNewGateDispatcherForBroadcasterAndEnv(t *testing.T) {
	unset := func(t *testing.T, key string) {
		t.Helper()
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	t.Run("redis default", func(t *testing.T) {
		unset(t, downlink.BroadcastDiscoveryEnv)
		unset(t, downlink.BroadcastGatesEnv)
		d, cleanup, err := NewGateDispatcherForBroadcaster(nil, nil, core.SingleServerScope())
		require.NoError(t, err)
		require.Nil(t, d)
		cleanup()
	})

	t.Run("static mode", func(t *testing.T) {
		unset(t, downlink.BroadcastDiscoveryEnv)
		t.Setenv(downlink.BroadcastGatesEnv, "127.0.0.1:19001")
		d, cleanup, err := NewGateDispatcherForBroadcaster(nil, nil, core.SingleServerScope())
		require.NoError(t, err)
		require.True(t, d.Enabled())
		cleanup()
	})

	t.Run("discovery mode via wire provider", func(t *testing.T) {
		unset(t, downlink.BroadcastGatesEnv)
		t.Setenv(downlink.BroadcastDiscoveryEnv, "1")

		// Legacy env-only constructor fails closed (never falls back to Redis).
		_, _, err := NewGateDispatcherFromEnv()
		require.Error(t, err)

		// Missing etcd client fails closed.
		label := &conf.Label{Profile: "DEV", Color: "blue"}
		_, _, err = NewGateDispatcherForBroadcaster(nil, label, core.SingleServerScope())
		require.Error(t, err)

		// Valid etcd client constructs discovery dispatcher.
		var fakeClient clientv3.Client
		d, cleanup, err := NewGateDispatcherForBroadcaster(&fakeClient, label, core.MultiSIDScope(7, "blue"))
		require.NoError(t, err)
		require.True(t, d.Enabled())
		cleanup()
	})
}
