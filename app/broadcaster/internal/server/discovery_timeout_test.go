package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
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
	broadcasterclient "github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type blockingJanusGate struct {
	gatev1.UnimplementedPushServiceServer
	calls  atomic.Int32
	stopCh chan struct{}
}

func startBlockingJanusGate(t *testing.T) (string, *blockingJanusGate) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	g := &blockingJanusGate{stopCh: make(chan struct{})}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, g)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		close(g.stopCh)
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis.Addr().String(), g
}

func (g *blockingJanusGate) Push(ctx context.Context, _ *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	g.calls.Add(1)
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-g.stopCh:
		return nil, status.Error(codes.Unavailable, "blocking gate stopped")
	}
}

func makeDiscoveryGateKVForGRPCAddr(t *testing.T, boot, node, grpcAddr string) *mvccpb.KeyValue {
	t.Helper()
	ap, err := netip.ParseAddrPort(grpcAddr)
	require.NoError(t, err)
	require.True(t, ap.Addr().Is4())
	require.NotZero(t, ap.Port())

	var auxPorts [5]uint16
	candidate := uint16(19100)
	for i := range auxPorts {
		for candidate == 0 || candidate == ap.Port() {
			candidate++
		}
		auxPorts[i] = candidate
		candidate++
	}

	ip := ap.Addr().String()
	inst := &registry.ServiceInstance{
		ID:      boot,
		Name:    "janus.gate.interface",
		Version: "v0.0.1",
		Metadata: map[string]string{
			profile.ServiceKey: "janus.gate.interface",
			profile.VersionKey: "v0.0.1",
			profile.ProfileKey: "DEV",
			profile.ColorKey:   "blue",
			profile.NodeKey:    node,
			"pantheon.boot":    boot,
		},
		Endpoints: []string{
			fmt.Sprintf("http://%s:%d", ip, auxPorts[0]),
			fmt.Sprintf("http://%s:%d", ip, auxPorts[1]),
			"grpc://" + grpcAddr,
			fmt.Sprintf("tcp://%s:%d", ip, auxPorts[2]),
			fmt.Sprintf("ws://%s:%d/ws", ip, auxPorts[3]),
			fmt.Sprintf("kcp://%s:%d", ip, auxPorts[4]),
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

func startDefaultDiscoveryBroadcasterPublisher(t *testing.T, src data.GateSnapshotSource) (*broadcasterclient.Publisher, *countingRedisHook) {
	t.Helper()
	discard := slog.New(slog.DiscardHandler)
	hook := &countingRedisHook{logTestRedisHook: logTestRedisHook{routeAddr: "gate-redis"}}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	rt, stopRT := core.NewRouteTableManager(rdb)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)

	// True production defaults: no SetDiscoveryTimeout, no SetTimeout, no SetDialOptions.
	disp, closeDisp, err := data.NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	t.Cleanup(closeDisp)

	dom := domain.NewPubDomain(ps, rt, disp, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)
	svc := service.NewBroadcasterService(uc, discard)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	// True server default: cfg.Grpc.Timeout == nil.
	cfg := &conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	gs := NewGRPCServer(cfg, discard, svc, gate, callers)
	grpcURL, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- gs.Start(t.Context()) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, gs.Stop(stopCtx))
		require.NoError(t, <-done)
	})

	disc := staticBroadcasterDiscovery{instances: []*registry.ServiceInstance{{
		ID:      "discovery-single",
		Name:    ServiceName,
		Version: "v0.0.1",
		Metadata: map[string]string{
			profile.ServiceKey: ServiceName,
			profile.ColorKey:   "blue",
		},
		Endpoints: []string{"grpc://" + grpcURL.Host},
	}}}
	conn, err := broadcasterclient.NewConn(discard, nil, disc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	waitBroadcasterPickerReady(t, conn, 1, false)

	return broadcasterclient.NewPublisher(conn), hook
}

func newDefaultNoticeBodies(text string) []*v1.PushBody {
	return []*v1.PushBody{{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: []byte(text),
	}}
}

func isContextOrStatusError(err, wantCtx error, wantCode codes.Code) bool {
	if errors.Is(err, wantCtx) {
		return true
	}
	if st, ok := status.FromError(err); ok && st.Code() == wantCode {
		return true
	}
	return false
}

func TestDiscoveryBroadcastDefaultTimeoutsWithPublisher(t *testing.T) {
	t.Parallel()

	healthyAddr, healthyGate := startMockJanusGate(t)
	healthyGate.set(true, metadata.Pairs(downlink.TrailerQueued, "2", downlink.TrailerFailed, "0"), nil)
	blockingAddr, blockingGate := startBlockingJanusGate(t)

	kvHealthy := makeDiscoveryGateKVForGRPCAddr(t, strings.Repeat("A", 26), "gate-a", healthyAddr)
	kvBlocking := makeDiscoveryGateKVForGRPCAddr(t, strings.Repeat("B", 26), "gate-b", blockingAddr)

	src := &discoveryStubSource{
		fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
			timer := time.NewTimer(500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timer.C:
			}
			// Reverse boot order to verify deterministic boot-ascending sorting ([queued, unknown]).
			return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvBlocking, kvHealthy}}, nil
		},
	}

	pub, hook := startDefaultDiscoveryBroadcasterPublisher(t, src)
	callCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")

	report, err := pub.BroadcastWithReport(callCtx, newDefaultNoticeBodies("default-timeout-notice"))
	require.Error(t, err)
	require.NotErrorIs(t, err, downlink.ErrUnavailable)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, report.Results)
	require.EqualValues(t, 1, healthyGate.calls.Load())
	require.EqualValues(t, 1, blockingGate.calls.Load())
	require.Equal(t, 1, src.count())
	require.Zero(t, hook.publishCount.Load())
}

func TestDiscoveryBroadcastDefaultTimeoutsCallerBudgetAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("shorter_caller_deadline_aborts_discovery_before_fanout", func(t *testing.T) {
		t.Parallel()

		healthyAddr, healthyGate := startMockJanusGate(t)
		healthyGate.set(true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"), nil)
		blockingAddr, blockingGate := startBlockingJanusGate(t)

		kvHealthy := makeDiscoveryGateKVForGRPCAddr(t, strings.Repeat("A", 26), "gate-a", healthyAddr)
		kvBlocking := makeDiscoveryGateKVForGRPCAddr(t, strings.Repeat("B", 26), "gate-b", blockingAddr)

		srcErrCh := make(chan error, 1)
		src := &discoveryStubSource{
			fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				timer := time.NewTimer(800 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					srcErrCh <- ctx.Err()
					return nil, ctx.Err()
				case <-timer.C:
					srcErrCh <- nil
					return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvBlocking, kvHealthy}}, nil
				}
			},
		}

		pub, hook := startDefaultDiscoveryBroadcasterPublisher(t, src)
		baseCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
		shortCtx, cancel := context.WithTimeout(baseCtx, 250*time.Millisecond)
		defer cancel()

		report, err := pub.BroadcastWithReport(shortCtx, newDefaultNoticeBodies("short-deadline-notice"))
		require.ErrorIs(t, err, downlink.ErrUnavailable)
		require.True(t, isContextOrStatusError(err, context.DeadlineExceeded, codes.DeadlineExceeded), "unexpected error: %v", err)
		require.Empty(t, report.Results)
		if src.count() > 0 {
			require.Error(t, <-srcErrCh)
		}
		require.Zero(t, healthyGate.calls.Load())
		require.Zero(t, blockingGate.calls.Load())
		require.Zero(t, hook.publishCount.Load())
	})

	t.Run("caller_cancel_during_discovery_propagates_without_gate_calls", func(t *testing.T) {
		t.Parallel()

		entered := make(chan struct{})
		srcErrCh := make(chan error, 1)
		src := &discoveryStubSource{
			fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				close(entered)
				<-ctx.Done()
				srcErrCh <- ctx.Err()
				return nil, ctx.Err()
			},
		}

		pub, hook := startDefaultDiscoveryBroadcasterPublisher(t, src)
		baseCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
		cancelCtx, cancel := context.WithCancel(baseCtx)
		defer cancel()

		callDone := make(chan struct{})
		cancelDone := make(chan struct{})
		go func() {
			defer close(cancelDone)
			select {
			case <-entered:
				cancel()
			case <-callDone:
			}
		}()

		report, err := pub.BroadcastWithReport(cancelCtx, newDefaultNoticeBodies("cancel-discovery-notice"))
		close(callDone)
		<-cancelDone

		require.ErrorIs(t, err, downlink.ErrUnavailable)
		require.True(t, isContextOrStatusError(err, context.Canceled, codes.Canceled), "unexpected error: %v", err)
		require.Empty(t, report.Results)
		require.Equal(t, 1, src.count())
		require.ErrorIs(t, <-srcErrCh, context.Canceled)
		require.Zero(t, hook.publishCount.Load())
	})
}

func TestStaticAndRedisBroadcastDefaultTimeoutsCompatibility(t *testing.T) {
	t.Parallel()

	t.Run("static_gates_with_blocking_gate_survives_default_timeouts", func(t *testing.T) {
		t.Parallel()

		healthyAddr, healthyGate := startMockJanusGate(t)
		healthyGate.set(true, metadata.Pairs(downlink.TrailerQueued, "2", downlink.TrailerFailed, "0"), nil)
		blockingAddr, blockingGate := startBlockingJanusGate(t)

		hook := &sharedRedisHook{routes: map[string]string{}}
		rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
		rdb.AddHook(hook)
		t.Cleanup(func() { _ = rdb.Close() })

		h := startBroadcasterHarness(t, rdb, core.Scope{MultiSID: false, SID: 1, Color: "blue"}, []string{healthyAddr, blockingAddr})
		conn, err := broadcasterclient.NewConn(slog.New(slog.DiscardHandler), nil, staticBroadcasterDiscovery{
			instances: []*registry.ServiceInstance{h.instance},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close()) })
		waitBroadcasterPickerReady(t, conn, 1, false)
		pub := broadcasterclient.NewPublisher(conn)

		callCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
		report, err := pub.BroadcastWithReport(callCtx, newDefaultNoticeBodies("static-compat-notice"))
		require.Error(t, err)
		require.NotErrorIs(t, err, downlink.ErrUnavailable)
		require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, report.Results)
		require.EqualValues(t, 1, healthyGate.calls.Load())
		require.EqualValues(t, 1, blockingGate.calls.Load())
		require.Empty(t, hook.snapshotPublished())
	})

	t.Run("redis_mode_broadcast_push_multicast_remain_compatible", func(t *testing.T) {
		t.Parallel()

		hook := &sharedRedisHook{
			routes: map[string]string{
				routetable.Key("janus.gate.interface", "blue", 17): "gate-single",
			},
		}
		rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
		rdb.AddHook(hook)
		t.Cleanup(func() { _ = rdb.Close() })

		h := startBroadcasterHarness(t, rdb, core.Scope{MultiSID: false, SID: 1, Color: "blue"}, nil)
		conn, err := broadcasterclient.NewConn(slog.New(slog.DiscardHandler), nil, staticBroadcasterDiscovery{
			instances: []*registry.ServiceInstance{h.instance},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close()) })
		waitBroadcasterPickerReady(t, conn, 1, false)
		pub := broadcasterclient.NewPublisher(conn)

		callCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
		bodies := newDefaultNoticeBodies("redis-compat-notice")

		require.NoError(t, pub.Broadcast(callCtx, bodies))
		require.NoError(t, pub.Push(callCtx, 17, bodies))
		mReport, err := pub.MulticastWithReport(callCtx, []int64{17}, bodies)
		require.NoError(t, err)
		require.Equal(t, multicast.Report{Confirmed: 1}, mReport)

		events := hook.snapshotPublished()
		require.Len(t, events, 3)
		require.Equal(t, "gate.broadcast.message", events[0].topic)
		require.Equal(t, "gate-single", events[1].topic)
		require.Equal(t, "gate-single", events[2].topic)
	})
}
