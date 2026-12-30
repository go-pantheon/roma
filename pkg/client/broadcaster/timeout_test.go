package broadcaster

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type stubClientTransport struct {
	operation string
}

func (stubClientTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (stubClientTransport) Endpoint() string                { return "grpc://127.0.0.1:9100" }
func (t stubClientTransport) Operation() string             { return t.operation }
func (stubClientTransport) RequestHeader() transport.Header { return nil }
func (stubClientTransport) ReplyHeader() transport.Header   { return nil }

func TestDefaultMethodTimeout(t *testing.T) {
	t.Parallel()
	require.Equal(t, DefaultBroadcastTimeout, defaultMethodTimeout(v1.PushService_Broadcast_FullMethodName))
	require.Equal(t, DefaultRPCTimeout, defaultMethodTimeout(v1.PushService_Push_FullMethodName))
	require.Equal(t, DefaultRPCTimeout, defaultMethodTimeout(v1.PushService_Multicast_FullMethodName))
	require.Equal(t, DefaultRPCTimeout, defaultMethodTimeout("/other.Service/Method"))
	require.Equal(t, DefaultRPCTimeout, defaultMethodTimeout(""))
}

func TestMethodTimeoutMiddlewareDeadlinesAndCancellation(t *testing.T) {
	t.Parallel()
	mw := methodTimeoutMiddleware()

	observeRemaining := func(ctx context.Context) time.Duration {
		var remaining time.Duration
		h := mw(func(callCtx context.Context, _ any) (any, error) {
			dl, ok := callCtx.Deadline()
			require.True(t, ok)
			remaining = time.Until(dl)
			return nil, callCtx.Err()
		})
		_, err := h(ctx, nil)
		require.NoError(t, err)
		return remaining
	}

	// Unbounded context gets 6s for Broadcast and 2s for Push/Multicast/missing transport.
	bcRem := observeRemaining(transport.NewClientContext(context.Background(), stubClientTransport{operation: v1.PushService_Broadcast_FullMethodName}))
	require.Greater(t, bcRem, 5*time.Second)
	require.LessOrEqual(t, bcRem, DefaultBroadcastTimeout+100*time.Millisecond)

	for _, op := range []string{
		v1.PushService_Push_FullMethodName,
		v1.PushService_Multicast_FullMethodName,
		"/other.Service/Method",
	} {
		rem := observeRemaining(transport.NewClientContext(context.Background(), stubClientTransport{operation: op}))
		require.Greater(t, rem, 1500*time.Millisecond, "op=%s", op)
		require.LessOrEqual(t, rem, DefaultRPCTimeout+100*time.Millisecond, "op=%s", op)
	}

	noTrRem := observeRemaining(context.Background())
	require.Greater(t, noTrRem, 1500*time.Millisecond)
	require.LessOrEqual(t, noTrRem, DefaultRPCTimeout+100*time.Millisecond)

	// Longer caller deadline is capped at the per-method default.
	longCtx, longCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer longCancel()
	bcLongRem := observeRemaining(transport.NewClientContext(longCtx, stubClientTransport{operation: v1.PushService_Broadcast_FullMethodName}))
	require.Greater(t, bcLongRem, 5*time.Second)
	require.LessOrEqual(t, bcLongRem, DefaultBroadcastTimeout+100*time.Millisecond)

	pushLongRem := observeRemaining(transport.NewClientContext(longCtx, stubClientTransport{operation: v1.PushService_Push_FullMethodName}))
	require.Greater(t, pushLongRem, 1500*time.Millisecond)
	require.LessOrEqual(t, pushLongRem, DefaultRPCTimeout+100*time.Millisecond)

	// Shorter caller deadline is strictly inherited without extension.
	for _, op := range []string{
		v1.PushService_Broadcast_FullMethodName,
		v1.PushService_Push_FullMethodName,
		v1.PushService_Multicast_FullMethodName,
	} {
		shortCtx, shortCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		rem := observeRemaining(transport.NewClientContext(shortCtx, stubClientTransport{operation: op}))
		shortCancel()
		require.LessOrEqual(t, rem, 200*time.Millisecond, "op=%s", op)
		require.Positive(t, rem, "op=%s", op)
	}

	// Caller cancellation propagates immediately.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	h := mw(func(callCtx context.Context, _ any) (any, error) {
		return nil, callCtx.Err()
	})
	_, err := h(transport.NewClientContext(canceledCtx, stubClientTransport{operation: v1.PushService_Broadcast_FullMethodName}), nil)
	require.ErrorIs(t, err, context.Canceled)
}

type deadlineInspectServer struct {
	v1.UnimplementedPushServiceServer

	mu            sync.Mutex
	broadcastWait time.Duration
	broadcastErr  error
	broadcastMD   metadata.MD
	pushWait      time.Duration
	observed      map[string]time.Duration
}

func (s *deadlineInspectServer) record(method string, ctx context.Context) {
	dl, ok := ctx.Deadline()
	var rem time.Duration
	if ok {
		rem = time.Until(dl)
	}
	s.mu.Lock()
	if s.observed == nil {
		s.observed = make(map[string]time.Duration)
	}
	s.observed[method] = rem
	s.mu.Unlock()
}

func (s *deadlineInspectServer) lastObserved(method string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observed[method]
}

func (s *deadlineInspectServer) setBehavior(broadcastWait time.Duration, broadcastMD metadata.MD, broadcastErr error, pushWait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broadcastWait = broadcastWait
	s.broadcastMD = broadcastMD
	s.broadcastErr = broadcastErr
	s.pushWait = pushWait
}

func (s *deadlineInspectServer) Push(ctx context.Context, _ *v1.PushRequest) (*v1.PushResponse, error) {
	s.record(v1.PushService_Push_FullMethodName, ctx)
	s.mu.Lock()
	wait := s.pushWait
	s.mu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	return &v1.PushResponse{}, nil
}

func (s *deadlineInspectServer) Multicast(ctx context.Context, _ *v1.MulticastRequest) (*v1.MulticastResponse, error) {
	s.record(v1.PushService_Multicast_FullMethodName, ctx)
	_ = grpc.SetTrailer(ctx, metadata.Pairs("roma-multicast-v1", "0,1,0,0"))
	return &v1.MulticastResponse{}, nil
}

func (s *deadlineInspectServer) Broadcast(ctx context.Context, _ *v1.BroadcastRequest) (*v1.BroadcastResponse, error) {
	s.record(v1.PushService_Broadcast_FullMethodName, ctx)
	s.mu.Lock()
	wait := s.broadcastWait
	trailer := s.broadcastMD
	retErr := s.broadcastErr
	s.mu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	if trailer != nil {
		_ = grpc.SetTrailer(ctx, trailer)
	}
	return &v1.BroadcastResponse{}, retErr
}

func TestConnPerMethodDefaultTimeouts(t *testing.T) {
	t.Parallel()
	var cfg net.ListenConfig
	lis, err := cfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &deadlineInspectServer{}
	grpcServer := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(grpcServer, health.NewServer())
	v1.RegisterPushServiceServer(grpcServer, srv)
	done := make(chan error, 1)
	go func() { done <- grpcServer.Serve(lis) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		assert.NoError(t, <-done)
	})

	d := discovery{&registry.ServiceInstance{
		Name:      serviceName,
		Metadata:  map[string]string{profile.ColorKey: "blue"},
		Endpoints: []string{"grpc://" + lis.Addr().String()},
	}}
	cc, err := NewConn(slog.New(slog.DiscardHandler), nil, d)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cc.ClientConnInterface.(*grpc.ClientConn).Close()) })
	pub := NewPublisher(cc)

	// Unbounded call context: Broadcast gets 6s, Push/Multicast stay at 2s.
	baseCtx := xcontext.AppendToServerContext(context.Background(), xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
	bodies := []*v1.PushBody{{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: []byte("notice"),
	}}
	okTrailer := metadata.Pairs(downlink.TrailerGates, "1", downlink.TrailerResults, "queued")
	srv.setBehavior(0, okTrailer, nil, 0)

	// 1. Publisher paths.
	report, err := pub.BroadcastWithReport(baseCtx, bodies)
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, report.Results)
	bcRem := srv.lastObserved(v1.PushService_Broadcast_FullMethodName)
	require.Greater(t, bcRem, 4*time.Second)
	require.LessOrEqual(t, bcRem, DefaultBroadcastTimeout+200*time.Millisecond)

	require.NoError(t, pub.Push(baseCtx, 17, bodies))
	pushRem := srv.lastObserved(v1.PushService_Push_FullMethodName)
	require.Greater(t, pushRem, 500*time.Millisecond)
	require.LessOrEqual(t, pushRem, DefaultRPCTimeout+200*time.Millisecond)

	_, err = pub.MulticastWithReport(baseCtx, []int64{17}, bodies)
	require.NoError(t, err)
	mcRem := srv.lastObserved(v1.PushService_Multicast_FullMethodName)
	require.Greater(t, mcRem, 500*time.Millisecond)
	require.LessOrEqual(t, mcRem, DefaultRPCTimeout+200*time.Millisecond)

	// 2. Direct Conn client paths (without Publisher) receive the same per-method defaults.
	directClient := v1.NewPushServiceClient(cc)
	_, err = directClient.Broadcast(baseCtx, &v1.BroadcastRequest{Color: "blue", Sid: 1, Bodies: bodies})
	require.NoError(t, err)
	directBCRem := srv.lastObserved(v1.PushService_Broadcast_FullMethodName)
	require.Greater(t, directBCRem, 4*time.Second)
	require.LessOrEqual(t, directBCRem, DefaultBroadcastTimeout+200*time.Millisecond)

	_, err = directClient.Push(baseCtx, &v1.PushRequest{Color: "blue", Uid: 17, Bodies: bodies})
	require.NoError(t, err)
	directPushRem := srv.lastObserved(v1.PushService_Push_FullMethodName)
	require.Greater(t, directPushRem, 500*time.Millisecond)
	require.LessOrEqual(t, directPushRem, DefaultRPCTimeout+200*time.Millisecond)

	_, err = directClient.Multicast(baseCtx, &v1.MulticastRequest{Color: "blue", Uids: []int64{17}, Bodies: bodies})
	require.NoError(t, err)
	directMCRem := srv.lastObserved(v1.PushService_Multicast_FullMethodName)
	require.Greater(t, directMCRem, 500*time.Millisecond)
	require.LessOrEqual(t, directMCRem, DefaultRPCTimeout+200*time.Millisecond)

	// 3. Broadcast > 2s (formerly clamped by Kratos 2s default) completes and preserves trailer report.
	partialTrailer := metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued,unknown")
	partialErr := status.Error(codes.Internal, "direct gate broadcast incomplete")
	srv.setBehavior(2200*time.Millisecond, partialTrailer, partialErr, 2500*time.Millisecond)

	report, err = pub.BroadcastWithReport(baseCtx, bodies)
	require.Error(t, err)
	require.NotErrorIs(t, err, downlink.ErrUnavailable)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, report.Results)

	// Push still enforces its 2s default and times out on a 2.5s server stall.
	err = pub.Push(baseCtx, 17, bodies)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))

	// 4. Caller shorter deadline and cancellation are respected for Broadcast.
	srv.setBehavior(5*time.Second, okTrailer, nil, 0)
	shortCtx, shortCancel := context.WithTimeout(baseCtx, 150*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	_, err = pub.BroadcastWithReport(shortCtx, bodies)
	require.ErrorIs(t, err, downlink.ErrUnavailable)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.Less(t, time.Since(start), time.Second)
	require.LessOrEqual(t, srv.lastObserved(v1.PushService_Broadcast_FullMethodName), 200*time.Millisecond)

	cancelCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	start = time.Now()
	_, err = pub.BroadcastWithReport(cancelCtx, bodies)
	require.ErrorIs(t, err, downlink.ErrUnavailable)
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Less(t, time.Since(start), time.Second)
}
