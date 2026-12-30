package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type fixedAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *fixedAddrConn) RemoteAddr() net.Addr { return c.remote }

type fixedAddrListener struct {
	net.Listener
	remote net.Addr
}

func (l *fixedAddrListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &fixedAddrConn{Conn: c, remote: l.remote}, nil
}

type discoveryStubSource struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
}

func (s *discoveryStubSource) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	s.mu.Lock()
	s.calls++
	fn := s.fn
	s.mu.Unlock()
	return fn(ctx, key, opts...)
}

func (s *discoveryStubSource) set(fn func(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fn = fn
}

func (s *discoveryStubSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func makeDiscoveryGateKV(t *testing.T, boot, prof, color, node string, basePort int) *mvccpb.KeyValue {
	t.Helper()
	const ip = "127.0.0.1"
	inst := &registry.ServiceInstance{
		ID:      boot,
		Name:    "janus.gate.interface",
		Version: "v0.0.1",
		Metadata: map[string]string{
			profile.ServiceKey: "janus.gate.interface",
			profile.VersionKey: "v0.0.1",
			profile.ProfileKey: prof,
			profile.ColorKey:   color,
			profile.NodeKey:    node,
			"pantheon.boot":    boot,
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
	raw, err := json.Marshal(inst)
	require.NoError(t, err)
	return &mvccpb.KeyValue{
		Key:   []byte("/microservices/janus.gate.interface/" + boot),
		Value: raw,
		Lease: 10,
	}
}

type bufJanusGate struct {
	gatev1.UnimplementedPushServiceServer
	lis     *bufconn.Listener
	mu      sync.Mutex
	pushed  bool
	trailer metadata.MD
	err     error
}

func startBufJanusGate(t *testing.T, pushed bool, trailer metadata.MD) *bufJanusGate {
	t.Helper()
	g := &bufJanusGate{
		lis:     bufconn.Listen(1 << 20),
		pushed:  pushed,
		trailer: trailer,
	}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, g)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(g.lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return g
}

func (g *bufJanusGate) Push(ctx context.Context, _ *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	g.mu.Lock()
	pushed := g.pushed
	trailer := g.trailer.Copy()
	rpcErr := g.err
	g.mu.Unlock()
	if trailer != nil {
		_ = grpc.SetTrailer(ctx, trailer)
	}
	if rpcErr != nil {
		return nil, rpcErr
	}
	return &gatev1.PushResponse{Pushed: pushed}, nil
}

func startDiscoveryBroadcasterBuf(t *testing.T, scope core.Scope, src data.GateSnapshotSource, dialer grpc.DialOption) (v1.PushServiceClient, http.Handler, *admission.Gate, *countingRedisHook, *syncBuffer) {
	t.Helper()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	hook := &countingRedisHook{logTestRedisHook: logTestRedisHook{routeAddr: "gate-redis"}}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	rt, stopRT, err := core.NewRouteTableManagerWithScope(rdb, scope)
	require.NoError(t, err)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)

	disp, closeDisp, err := data.NewDiscoveryGateDispatcher(src, "DEV", "blue", scope.MultiSID, scope.SID.Int64())
	require.NoError(t, err)
	t.Cleanup(closeDisp)
	disp.SetDialOptions(dialer)

	dom := domain.NewPubDomain(ps, rt, disp, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)
	svc := service.NewBroadcasterService(uc, discard)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	var grpcBuf syncBuffer
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{},
		Grpc: &conf.Server_GRPC{},
	}
	hs := NewHTTPServerWithScope(cfg, discard, svc, gate, callers, scope)
	gs := NewGRPCServerWithScope(cfg, slog.New(slog.NewJSONHandler(&grpcBuf, nil)), svc, gate, callers, scope)

	rawLis := bufconn.Listen(1 << 20)
	lis := &fixedAddrListener{
		Listener: rawLis,
		remote:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321},
	}
	done := make(chan error, 1)
	go func() { done <- gs.Serve(lis) }()
	t.Cleanup(func() {
		require.NoError(t, gs.Stop(context.Background()))
		require.NoError(t, <-done)
	})

	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return rawLis.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	return v1.NewPushServiceClient(cc), hs, gate, hook, &grpcBuf
}

func TestDiscoveryBroadcasterGRPCAndHTTP501(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	bootB := strings.Repeat("B", 26)
	bootD := strings.Repeat("D", 26)
	bootNoise := strings.Repeat("Z", 26)
	kvA := makeDiscoveryGateKV(t, bootA, "DEV", "blue", "gate-a", 19100)
	kvB := makeDiscoveryGateKV(t, bootB, "DEV", "blue", "gate-b", 19200)
	kvD := makeDiscoveryGateKV(t, bootD, "DEV", "blue", "gate-d", 19400)
	kvNoise := makeDiscoveryGateKV(t, bootNoise, "PROD", "green", "gate-noise", 19900)

	gateA := startBufJanusGate(t, true, metadata.Pairs(downlink.TrailerQueued, "2", downlink.TrailerFailed, "0"))
	gateB := startBufJanusGate(t, false, metadata.Pairs(downlink.TrailerQueued, "0", downlink.TrailerFailed, "0"))

	dialer := grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
		switch target {
		case "127.0.0.1:19102":
			return gateA.lis.DialContext(ctx)
		case "127.0.0.1:19202":
			return gateB.lis.DialContext(ctx)
		default:
			return nil, errors.New("unreachable")
		}
	})

	src := &discoveryStubSource{}
	rpc, hs, gate, hook, grpcBuf := startDiscoveryBroadcasterBuf(t, core.SingleServerScope(), src, dialer)

	// 1. HTTP /broadcast returns 501 without calling etcd or Redis; /push remains 200.
	reqHTTP := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/broadcast", strings.NewReader(`{"color":"blue","sid":1}`))
	reqHTTP.RemoteAddr = "127.0.0.1:12345"
	reqHTTP.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hs.ServeHTTP(w, reqHTTP)
	require.Equal(t, http.StatusNotImplemented, w.Code)
	require.Zero(t, src.count())
	require.Zero(t, hook.publishCount.Load())

	pushHTTP := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(`{"uid":17,"color":"blue"}`))
	pushHTTP.RemoteAddr = "127.0.0.1:12345"
	pushHTTP.Header.Set("Content-Type", "application/json")
	wPush := httptest.NewRecorder()
	hs.ServeHTTP(wPush, pushHTTP)
	require.Equal(t, http.StatusOK, wPush.Code)
	pubsBefore := hook.publishCount.Load()

	validReq := &v1.BroadcastRequest{
		Color: "blue",
		Sid:   1,
		Bodies: []*v1.PushBody{{
			Mod:  downlink.AnnouncementMod,
			Seq:  downlink.AnnouncementSeq,
			Data: []byte("DISCOVERY-SECRET-TEXT"),
		}},
	}

	// 2. Empty discovery set -> Unavailable, NO trailers, ParseReport => ErrUnavailable, zero Redis fallback.
	src.set(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{}, nil
	})
	var trailer metadata.MD
	_, err := rpc.Broadcast(t.Context(), validReq, grpc.Trailer(&trailer))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Empty(t, trailer.Get(downlink.TrailerResults))
	_, parseErr := downlink.ParseReport(trailer, err)
	require.ErrorIs(t, parseErr, downlink.ErrUnavailable)
	require.Equal(t, pubsBefore, hook.publishCount.Load())

	// 3. All-empty gate (+ non-matching profile/color noise) -> OK with [empty] trailer (distinct from empty discovery set).
	src.set(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvB, kvNoise}}, nil
	})
	trailer = nil
	_, err = rpc.Broadcast(t.Context(), validReq, grpc.Trailer(&trailer))
	require.NoError(t, err)
	report, parseErr := downlink.ParseReport(trailer, err)
	require.NoError(t, parseErr)
	require.Equal(t, []downlink.Status{downlink.StatusEmpty}, report.Results)

	// 4. Healthy + stale unreachable -> non-OK with valid [queued, unknown] trailer, zero Redis fallback.
	src.set(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvD, kvA}}, nil
	})
	trailer = nil
	_, err = rpc.Broadcast(t.Context(), validReq, grpc.Trailer(&trailer))
	require.Error(t, err)
	report, parseErr = downlink.ParseReport(trailer, err)
	require.ErrorIs(t, parseErr, err)
	require.NotErrorIs(t, parseErr, downlink.ErrUnavailable)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, report.Results)
	require.Equal(t, pubsBefore, hook.publishCount.Load())

	// 5. Wrong color -> PermissionDenied, no trailer, etcd not called.
	callsBefore := src.count()
	trailer = nil
	_, err = rpc.Broadcast(t.Context(), &v1.BroadcastRequest{
		Color:  "green",
		Sid:    1,
		Bodies: validReq.Bodies,
	}, grpc.Trailer(&trailer))
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Empty(t, trailer.Get(downlink.TrailerResults))
	require.Equal(t, callsBefore, src.count())

	// 6. Announcement body stays redacted in gRPC logs.
	require.NotContains(t, grpcBuf.String(), "DISCOVERY-SECRET-TEXT")

	// 7. Admission drain still takes precedence over discovery and HTTP 501.
	gate.BeginDrain()
	_, err = rpc.Broadcast(t.Context(), validReq)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, callsBefore, src.count())

	wDrain := httptest.NewRecorder()
	drainReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/broadcast", strings.NewReader(`{}`))
	drainReq.RemoteAddr = "127.0.0.1:12345"
	hs.ServeHTTP(wDrain, drainReq)
	require.Equal(t, http.StatusServiceUnavailable, wDrain.Code)
}

func TestDiscoveryBroadcasterMultiSIDEnforcesRoutingAndAnnouncementSID(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	kvA := makeDiscoveryGateKV(t, bootA, "DEV", "blue", "gate-a", 19100)
	gateA := startBufJanusGate(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	dialer := grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return gateA.lis.DialContext(ctx)
	})

	src := &discoveryStubSource{
		fn: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA}}, nil
		},
	}
	rpc, hs, _, hook, _ := startDiscoveryBroadcasterBuf(t, core.MultiSIDScope(7, "blue"), src, dialer)

	// HTTP /broadcast still 501 in multi-SID discovery mode.
	w := httptest.NewRecorder()
	httpReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/broadcast", strings.NewReader(`{}`))
	httpReq.RemoteAddr = "127.0.0.1:12345"
	hs.ServeHTTP(w, httpReq)
	require.Equal(t, http.StatusNotImplemented, w.Code)

	bodies := []*v1.PushBody{{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: []byte("multi-sid-notice"),
	}}

	// Routing header SID=7, but announcement req.Sid=1 -> PermissionDenied before etcd!
	okHeaderCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		BroadcasterSIDHeader, "7",
		xcontext.CtxColor, "blue",
	))
	var trailer metadata.MD
	_, err := rpc.Broadcast(okHeaderCtx, &v1.BroadcastRequest{Color: "blue", Sid: 1, Bodies: bodies}, grpc.Trailer(&trailer))
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Empty(t, trailer.Get(downlink.TrailerResults))
	require.Zero(t, src.count())
	require.Zero(t, hook.publishCount.Load())

	// Routing header SID=1, req.Sid=7 -> PermissionDenied by multiSIDGuard before etcd!
	wrongHeaderCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		BroadcasterSIDHeader, "1",
		xcontext.CtxColor, "blue",
	))
	_, err = rpc.Broadcast(wrongHeaderCtx, &v1.BroadcastRequest{Color: "blue", Sid: 7, Bodies: bodies})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Zero(t, src.count())

	// Both routing header SID=7 and req.Sid=7 -> succeeds with [queued] trailer.
	trailer = nil
	_, err = rpc.Broadcast(okHeaderCtx, &v1.BroadcastRequest{Color: "blue", Sid: 7, Bodies: bodies}, grpc.Trailer(&trailer))
	require.NoError(t, err)
	rep, parseErr := downlink.ParseReport(trailer, err)
	require.NoError(t, parseErr)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.Equal(t, 1, src.count())
	require.Zero(t, hook.publishCount.Load())
}
