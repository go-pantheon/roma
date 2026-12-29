package broadcaster

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type capturedLog struct {
	message string
	attrs   map[string]slog.Value
	dups    []string
}

type logCapture struct {
	mu      sync.Mutex
	records []capturedLog
	buf     bytes.Buffer
}

func (c *logCapture) logger() *slog.Logger {
	jsonHandler := slog.NewJSONHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(&captureHandler{capture: c, next: jsonHandler})
}

func (c *logCapture) snapshot() ([]capturedLog, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	recs := slices.Clone(c.records)
	return recs, c.buf.String()
}

type captureHandler struct {
	capture *logCapture
	next    slog.Handler
	prefix  []slog.Attr
}

func (h *captureHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *captureHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value)
	var dups []string
	recordAttr := func(a slog.Attr) bool {
		if a.Equal(slog.Attr{}) {
			return true
		}
		if _, exists := attrs[a.Key]; exists {
			dups = append(dups, a.Key)
		}
		attrs[a.Key] = a.Value.Resolve()
		return true
	}
	for _, a := range h.prefix {
		recordAttr(a)
	}
	r.Attrs(recordAttr)

	h.capture.mu.Lock()
	h.capture.records = append(h.capture.records, capturedLog{
		message: r.Message,
		attrs:   attrs,
		dups:    dups,
	})
	err := h.next.Handle(ctx, r)
	h.capture.mu.Unlock()
	return err
}

func (h *captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.prefix)+len(attrs))
	merged = append(merged, h.prefix...)
	merged = append(merged, attrs...)
	return &captureHandler{
		capture: h.capture,
		next:    h.next.WithAttrs(attrs),
		prefix:  merged,
	}
}

func (h *captureHandler) WithGroup(name string) slog.Handler {
	return &captureHandler{
		capture: h.capture,
		next:    h.next.WithGroup(name),
		prefix:  h.prefix,
	}
}

type logTestServer struct {
	v1.UnimplementedPushServiceServer
	mu      sync.Mutex
	trailer metadata.MD
	err     error
}

func (s *logTestServer) setReply(trailer metadata.MD, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trailer = trailer
	s.err = err
}

func (s *logTestServer) reply() (metadata.MD, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trailer, s.err
}

func (s *logTestServer) Push(_ context.Context, _ *v1.PushRequest) (*v1.PushResponse, error) {
	_, err := s.reply()
	return &v1.PushResponse{}, err
}

func (s *logTestServer) Multicast(ctx context.Context, _ *v1.MulticastRequest) (*v1.MulticastResponse, error) {
	trailer, err := s.reply()
	if trailer != nil {
		_ = grpc.SetTrailer(ctx, trailer)
	}
	return &v1.MulticastResponse{}, err
}

func (s *logTestServer) Broadcast(_ context.Context, _ *v1.BroadcastRequest) (*v1.BroadcastResponse, error) {
	_, err := s.reply()
	return &v1.BroadcastResponse{}, err
}

type panicPerRPCCreds struct {
	msg string
}

func (p panicPerRPCCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	panic(p.msg)
}

func (panicPerRPCCreds) RequireTransportSecurity() bool { return false }

func newLoggedClient(t *testing.T, srv *logTestServer, logger *slog.Logger) (*Conn, *Publisher) {
	t.Helper()
	var cfg net.ListenConfig
	lis, err := cfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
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
	cc, err := NewConn(logger, NewGateRouteTable(nil), d)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cc.ClientConnInterface.(*grpc.ClientConn).Close()) })
	return cc, NewPublisher(cc)
}

type wantLogEntry struct {
	operation string
	result    string
}

func assertBroadcastClientLogs(t *testing.T, capture *logCapture, want []wantLogEntry, forbidden []string) {
	t.Helper()
	recs, raw := capture.snapshot()
	require.Len(t, recs, len(want), "raw logs:\n%s", raw)
	for i, exp := range want {
		rec := recs[i]
		require.Equal(t, "broadcast request", rec.message, "record %d raw:\n%s", i, raw)
		require.Empty(t, rec.dups, "record %d duplicate attrs", i)
		require.Len(t, rec.attrs, 5, "record %d attrs=%v raw:\n%s", i, rec.attrs, raw)
		require.Equal(t, slog.KindString, rec.attrs["role"].Kind())
		require.Equal(t, "client", rec.attrs["role"].String())
		require.Equal(t, slog.KindString, rec.attrs["transport"].Kind())
		require.Equal(t, "grpc", rec.attrs["transport"].String())
		require.Equal(t, slog.KindString, rec.attrs["operation"].Kind())
		require.Equal(t, exp.operation, rec.attrs["operation"].String())
		require.Equal(t, slog.KindString, rec.attrs["result"].Kind())
		require.Equal(t, exp.result, rec.attrs["result"].String())
		require.Equal(t, slog.KindDuration, rec.attrs["duration"].Kind())
		require.GreaterOrEqual(t, rec.attrs["duration"].Duration(), time.Duration(0))
	}
	for _, token := range forbidden {
		require.NotContains(t, raw, token, "sensitive marker leaked into client log")
	}
}

func TestClientBroadcastLogsRedactedAcrossSuccessAndError(t *testing.T) {
	t.Parallel()

	srv := &logTestServer{}
	capture := &logCapture{}
	_, pub := newLoggedClient(t, srv, capture.logger())

	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "991006")
	bodies := []*v1.PushBody{{Data: []byte("SECRET_CLIENT_BODY_TOKEN_XYZ")}}
	uids := []int64{991002, 991003, 991004, 991005}

	require.NoError(t, pub.Push(ctx, 991001, bodies))
	require.NoError(t, pub.Multicast(ctx, uids, bodies))
	require.NoError(t, pub.Broadcast(ctx, bodies))

	rpcErr := status.Error(codes.Unavailable, "SECRET_ERROR_REASON_TOKEN uid=991002 body=SECRET_CLIENT_BODY_TOKEN_XYZ")
	srv.setReply(metadata.Pairs("roma-multicast-v1", "1,1,1,1"), rpcErr)

	err := pub.Push(ctx, 991001, bodies)
	require.ErrorIs(t, err, rpcErr)

	report, err := pub.MulticastWithReport(ctx, uids, bodies)
	require.ErrorIs(t, err, rpcErr)
	require.False(t, errors.Is(err, multicast.ErrUnavailable))
	require.Equal(t, multicast.Report{Missing: 1, Confirmed: 1, Rejected: 1, Unknown: 1}, report)

	err = pub.Broadcast(ctx, bodies)
	require.ErrorIs(t, err, rpcErr)

	assertBroadcastClientLogs(t, capture, []wantLogEntry{
		{operation: "Push", result: "ok"},
		{operation: "Multicast", result: "ok"},
		{operation: "Broadcast", result: "ok"},
		{operation: "Push", result: "error"},
		{operation: "Multicast", result: "error"},
		{operation: "Broadcast", result: "error"},
	}, []string{
		"991001", "991002", "991003", "991004", "991005", "991006",
		"SECRET_CLIENT_BODY_TOKEN_XYZ",
		"SECRET_ERROR_REASON_TOKEN",
	})
}

func TestClientBroadcastRecoveryRedactedAndReusable(t *testing.T) {
	t.Parallel()

	srv := &logTestServer{}
	capture := &logCapture{}
	cc, pub := newLoggedClient(t, srv, capture.logger())

	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "991009")
	req := &v1.PushRequest{
		Color:  "blue",
		Uid:    991007,
		Bodies: []*v1.PushBody{{Data: []byte("SECRET_PANIC_BODY_TOKEN")}},
	}
	panicOpt := grpc.PerRPCCredentials(panicPerRPCCreds{
		msg: "SECRET_PANIC_VALUE_TOKEN uid=991007",
	})

	err := cc.Invoke(ctx, v1.PushService_Push_FullMethodName, req, &v1.PushResponse{}, panicOpt)
	require.ErrorIs(t, err, recovery.ErrUnknownRequest)

	err = cc.Invoke(ctx, "/broadcaster.service.push.v1.PushService/UnknownOp", req, &v1.PushResponse{}, panicOpt)
	require.ErrorIs(t, err, recovery.ErrUnknownRequest)

	// Confirm the same client remains healthy after recovering from panics.
	require.NoError(t, pub.Push(ctx, 991008, []*v1.PushBody{{Data: []byte("SECRET_AFTER_RECOVERY_BODY")}}))

	assertBroadcastClientLogs(t, capture, []wantLogEntry{
		{operation: "Push", result: "panic"},
		{operation: "unknown", result: "panic"},
		{operation: "Push", result: "ok"},
	}, []string{
		"991007", "991008", "991009",
		"SECRET_PANIC_BODY_TOKEN",
		"SECRET_PANIC_VALUE_TOKEN",
		"SECRET_AFTER_RECOVERY_BODY",
		"goroutine ",
		"panicPerRPCCreds",
	})
}
