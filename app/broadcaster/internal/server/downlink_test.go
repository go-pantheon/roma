package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type mockJanusGate struct {
	gatev1.UnimplementedPushServiceServer
	mu      sync.Mutex
	calls   atomic.Int32
	pushed  bool
	trailer metadata.MD
	err     error
}

func (g *mockJanusGate) set(pushed bool, trailer metadata.MD, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pushed = pushed
	g.trailer = trailer
	g.err = err
}

func (g *mockJanusGate) Push(ctx context.Context, _ *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	g.calls.Add(1)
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

func startMockJanusGate(t *testing.T) (string, *mockJanusGate) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	mock := &mockJanusGate{}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, mock)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis.Addr().String(), mock
}

type countingRedisHook struct {
	logTestRedisHook
	publishCount atomic.Int32
}

func (h *countingRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	base := h.logTestRedisHook.ProcessPipelineHook(next)
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.publishCount.Add(int32(len(cmds)))
		return base(ctx, cmds)
	}
}

func TestDirectGateBroadcastServerAndHTTP501(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	addr1, gate1 := startMockJanusGate(t)
	addr2, gate2 := startMockJanusGate(t)

	var lc net.ListenConfig
	closedLis, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closedLis.Addr().String()
	require.NoError(t, closedLis.Close())

	hook := &countingRedisHook{logTestRedisHook: logTestRedisHook{routeAddr: "gate-endpoint-1"}}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt, stopRT := core.NewRouteTableManager(rdb)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)

	dispatcher, closeDisp, err := data.NewGateDispatcher([]string{addr1, addr2})
	require.NoError(t, err)
	t.Cleanup(closeDisp)

	dom := domain.NewPubDomain(ps, rt, dispatcher, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)
	svc := service.NewBroadcasterService(uc, discard)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	var grpcBuf syncBuffer
	grpcLogger := slog.New(slog.NewJSONHandler(&grpcBuf, nil))
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}
	hs := NewHTTPServer(cfg, discard, svc, gate, callers)
	gs := NewGRPCServer(cfg, grpcLogger, svc, gate, callers)

	httpURL, err := hs.Endpoint()
	require.NoError(t, err)
	grpcURL, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 2)
	go func() { done <- hs.Start(ctx) }()
	go func() { done <- gs.Start(ctx) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, hs.Stop(stopCtx))
		require.NoError(t, gs.Stop(stopCtx))
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	})

	httpClient := &http.Client{Transport: &http.Transport{}}
	defer httpClient.CloseIdleConnections()
	post := func(path, body string) int {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+httpURL.Host+path, r)
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := httpClient.Do(req)
		require.NoError(t, doErr)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	// 1. HTTP Broadcast returns 501 (both with JSON body and empty body), touching neither gate nor Redis.
	require.Equal(t, http.StatusNotImplemented, post("/broadcast", `{"color":"blue","sid":1}`))
	require.Equal(t, http.StatusNotImplemented, post("/broadcast", ""))
	require.Zero(t, gate1.calls.Load())
	require.Zero(t, gate2.calls.Load())
	require.Zero(t, hook.publishCount.Load())

	// 2. HTTP Push and Multicast remain unaffected (200 OK).
	require.Equal(t, http.StatusOK, post("/push", `{"uid":101,"color":"blue"}`))
	require.Equal(t, http.StatusOK, post("/multicast", `{"uids":[101],"color":"blue"}`))
	pubBeforeBroadcast := hook.publishCount.Load()
	require.EqualValues(t, 2, pubBeforeBroadcast)

	// 3. Direct non-gRPC Go call to BroadcasterService.Broadcast also rejects with 501.
	_, err = svc.Broadcast(ctx, &v1.BroadcastRequest{Color: "blue", Sid: 1})
	require.Error(t, err)

	// 4. gRPC direct broadcast tests.
	cc, err := grpc.NewClient("passthrough:///"+grpcURL.Host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	rpc := v1.NewPushServiceClient(cc)

	validReq := &v1.BroadcastRequest{
		Color: "blue",
		Sid:   1,
		Bodies: []*v1.PushBody{{
			Mod:  downlink.AnnouncementMod,
			Seq:  downlink.AnnouncementSeq,
			Data: []byte("SECRET-ANNOUNCEMENT-TEXT"),
		}},
	}

	// 4a. queued + empty => OK with exact ordered trailers, 0 Redis fallback.
	gate1.set(true, metadata.Pairs(downlink.TrailerQueued, "2", downlink.TrailerFailed, "0"), nil)
	gate2.set(false, metadata.Pairs(downlink.TrailerQueued, "0", downlink.TrailerFailed, "0"), nil)
	var trailer metadata.MD
	_, err = rpc.Broadcast(ctx, validReq, grpc.Trailer(&trailer))
	require.NoError(t, err)
	report, parseErr := downlink.ParseReport(trailer, err)
	require.NoError(t, parseErr)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusEmpty}, report.Results)
	require.EqualValues(t, 1, gate1.calls.Load())
	require.EqualValues(t, 1, gate2.calls.Load())
	require.Equal(t, pubBeforeBroadcast, hook.publishCount.Load())

	// 4b. queued + rejected => non-OK with trailers preserved, 0 Redis fallback.
	gate1.set(true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"), nil)
	gate2.set(false, metadata.Pairs(downlink.TrailerRejected, "1"), status.Error(codes.PermissionDenied, "denied"))
	trailer = nil
	_, err = rpc.Broadcast(ctx, validReq, grpc.Trailer(&trailer))
	require.Error(t, err)
	report, parseErr = downlink.ParseReport(trailer, err)
	require.ErrorIs(t, parseErr, err)
	require.NotErrorIs(t, parseErr, downlink.ErrUnavailable)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusRejected}, report.Results)
	require.EqualValues(t, 2, gate1.calls.Load())
	require.EqualValues(t, 2, gate2.calls.Load())
	require.Equal(t, pubBeforeBroadcast, hook.publishCount.Load())

	// 4c. Private/invalid announcement rejected BEFORE calling any gate (InvalidArgument, no trailer).
	trailer = nil
	_, err = rpc.Broadcast(ctx, &v1.BroadcastRequest{
		Color:  "blue",
		Sid:    1,
		Bodies: []*v1.PushBody{{Mod: 1, Seq: 1, Data: []byte("private")}},
	}, grpc.Trailer(&trailer))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Empty(t, trailer.Get(downlink.TrailerResults))
	require.EqualValues(t, 2, gate1.calls.Load())
	require.EqualValues(t, 2, gate2.calls.Load())

	// 4d. Broadcast logs remain strictly redacted (no announcement payload).
	require.NotContains(t, grpcBuf.String(), "SECRET-ANNOUNCEMENT-TEXT")

	// 5. Partial unreachable gate (live + closed port) => queued,unknown, 0 retry.
	dispPartial, closePartial, err := data.NewGateDispatcher([]string{addr1, closedAddr})
	require.NoError(t, err)
	t.Cleanup(closePartial)
	gate1.set(true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"), nil)
	partialReport := dispPartial.Broadcast(ctx, "blue", 1, validReq.Bodies[0])
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}, partialReport.Results)
	require.EqualValues(t, 3, gate1.calls.Load())

	// 6. Unauthorized caller and unready gate still take precedence over 501 on HTTP /broadcast.
	gate.BeginDrain()
	require.Equal(t, http.StatusServiceUnavailable, post("/broadcast", `{"color":"blue","sid":1}`))

	denyCallers, err := ParseCallers("192.0.2.9")
	require.NoError(t, err)
	hsDeny := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}}, discard, svc, gate, denyCallers)
	denyURL, err := hsDeny.Endpoint()
	require.NoError(t, err)
	denyDone := make(chan error, 1)
	go func() { denyDone <- hsDeny.Start(ctx) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, hsDeny.Stop(stopCtx))
		require.NoError(t, <-denyDone)
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+denyURL.Host+"/broadcast", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}
