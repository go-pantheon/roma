package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type stubRedisErr string

func (e stubRedisErr) Error() string { return string(e) }
func (stubRedisErr) RedisError()     {}

type logTestRedisHook struct {
	mu           sync.Mutex
	publishErr   error
	publishPanic string
	routeAddr    string
}

func (h *logTestRedisHook) set(publishErr error, publishPanic string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.publishErr = publishErr
	h.publishPanic = publishPanic
}

func (h *logTestRedisHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, stubRedisErr("unexpected dial")
	}
}

func (h *logTestRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		addr := h.routeAddr
		h.mu.Unlock()

		switch c := cmd.(type) {
		case *redis.StringCmd:
			if addr == "" {
				c.SetErr(redis.Nil)
				return redis.Nil
			}
			c.SetVal(addr)
			return nil
		case *redis.SliceCmd:
			n := max(len(c.Args())-1, 0)
			vals := make([]any, n)
			for i := range n {
				if addr != "" {
					vals[i] = addr
				}
			}
			c.SetVal(vals)
			return nil
		default:
			return nil
		}
	}
}

func (h *logTestRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		h.mu.Lock()
		pubErr := h.publishErr
		pubPanic := h.publishPanic
		h.mu.Unlock()

		if pubPanic != "" {
			panic(pubPanic)
		}

		for _, cmd := range cmds {
			intCmd, ok := cmd.(*redis.IntCmd)
			if !ok {
				continue
			}
			if pubErr != nil {
				intCmd.SetErr(pubErr)
				continue
			}
			intCmd.SetVal(1)
		}
		return pubErr
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func parseServerLogs(t *testing.T, buf *syncBuffer) []map[string]any {
	t.Helper()

	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		out = append(out, rec)
	}
	return out
}

func assertBroadcasterLogRecord(t *testing.T, rec map[string]any, level, transportName, op, result string) {
	t.Helper()

	allowed := map[string]struct{}{
		"time": {}, "level": {}, "msg": {},
		"role": {}, "transport": {}, "operation": {}, "result": {}, "duration": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected attribute %q", k)
	}
	require.Equal(t, level, rec["level"])
	require.Equal(t, "broadcast request", rec["msg"])
	require.Equal(t, "server", rec["role"])
	require.Equal(t, transportName, rec["transport"])
	require.Equal(t, op, rec["operation"])
	require.Equal(t, result, rec["result"])
	dur, ok := rec["duration"].(float64)
	require.True(t, ok)
	require.GreaterOrEqual(t, dur, float64(0))
}

func newTestBroadcasterService(t *testing.T, hook *logTestRedisHook) *service.BroadcasterService {
	t.Helper()

	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt, stopRT := core.NewRouteTableManager(rdb)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)
	dom := domain.NewPubDomain(ps, rt, nil, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)

	return service.NewBroadcasterService(uc, discard)
}

func TestServerSanitizedLoggingAndRecovery(t *testing.T) {
	t.Parallel()

	const (
		reqMarker   = "BROADCAST-REQ-SECRET-MARKER"
		errMarker   = "BROADCAST-ERR-SECRET-MARKER"
		panicMarker = "BROADCAST-PANIC-SECRET-MARKER"
	)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hook := &logTestRedisHook{routeAddr: "gate-endpoint-1"}
	svc := newTestBroadcasterService(t, hook)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	var httpBuf, grpcBuf syncBuffer
	httpLogger := slog.New(slog.NewJSONHandler(&httpBuf, nil))
	grpcLogger := slog.New(slog.NewJSONHandler(&grpcBuf, nil))

	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}
	hs := NewHTTPServer(cfg, httpLogger, svc, gate, callers)
	gs := NewGRPCServer(cfg, grpcLogger, svc, gate, callers)

	httpURL, err := hs.Endpoint()
	require.NoError(t, err)
	grpcURL, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 2)
	go func() { done <- hs.Start(ctx) }()
	go func() { done <- gs.Start(ctx) }()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, hs.Stop(stopCtx))
		require.NoError(t, gs.Stop(stopCtx))
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	}()

	httpClient := &http.Client{Transport: &http.Transport{}}
	defer httpClient.CloseIdleConnections()

	post := func(path, body string) int {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+httpURL.Host+path, strings.NewReader(body))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := httpClient.Do(req)
		require.NoError(t, doErr)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	// HTTP: ok, business error, panic recovery, post-panic ok.
	hook.set(nil, "")
	require.Equal(t, http.StatusOK, post("/broadcast", `{"color":"`+reqMarker+`","sid":1}`))

	hook.set(stubRedisErr("ERR "+errMarker), "")
	require.Equal(t, http.StatusInternalServerError, post("/push", `{"uid":101,"color":"`+reqMarker+`"}`))

	hook.set(nil, panicMarker)
	require.Equal(t, http.StatusInternalServerError, post("/broadcast", `{"color":"`+reqMarker+`","sid":2}`))

	hook.set(nil, "")
	require.Equal(t, http.StatusOK, post("/broadcast", `{"color":"`+reqMarker+`","sid":3}`))

	// gRPC: ok, business error with multicast trailer preserved, panic recovery, post-panic ok.
	conn, err := grpc.NewClient("passthrough:///"+grpcURL.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()

	rpc := v1.NewPushServiceClient(conn)

	hook.set(nil, "")
	_, err = rpc.Push(ctx, &v1.PushRequest{Uid: 101, Color: reqMarker, Bodies: []*v1.PushBody{{Data: []byte(reqMarker)}}})
	require.NoError(t, err)

	hook.set(stubRedisErr("ERR "+errMarker), "")
	var trailer metadata.MD
	_, err = rpc.Multicast(ctx, &v1.MulticastRequest{Uids: []int64{101}, Color: reqMarker, Bodies: []*v1.PushBody{{Data: []byte(reqMarker)}}}, grpc.Trailer(&trailer))
	require.Error(t, err)
	report, parseErr := multicast.Parse(trailer, 1, err)
	require.ErrorIs(t, parseErr, err)
	require.NotErrorIs(t, parseErr, multicast.ErrUnavailable)
	require.Equal(t, multicast.Report{Rejected: 1}, report)

	hook.set(nil, panicMarker)
	_, err = rpc.Broadcast(ctx, &v1.BroadcastRequest{Color: reqMarker, Sid: 4, Bodies: []*v1.PushBody{{Data: []byte(reqMarker)}}})
	require.Equal(t, codes.Internal, status.Code(err))

	hook.set(nil, "")
	_, err = rpc.Broadcast(ctx, &v1.BroadcastRequest{Color: reqMarker, Sid: 5})
	require.NoError(t, err)

	// Admission rejection happens before logging middleware and emits no broadcast request log.
	gate.BeginDrain()
	require.Equal(t, http.StatusServiceUnavailable, post("/broadcast", `{"color":"`+reqMarker+`","sid":6}`))
	_, err = rpc.Broadcast(ctx, &v1.BroadcastRequest{Color: reqMarker, Sid: 6})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Zero(t, gate.Status().Inflight)

	// Verify strict log schema and absence of sensitive markers on both transports.
	for _, raw := range []string{httpBuf.String(), grpcBuf.String()} {
		for _, marker := range []string{reqMarker, errMarker, panicMarker, "goroutine", "logging_test.go"} {
			require.NotContains(t, raw, marker)
		}
	}

	httpRecs := parseServerLogs(t, &httpBuf)
	require.Len(t, httpRecs, 4)
	assertBroadcasterLogRecord(t, httpRecs[0], "INFO", "http", "Broadcast", "ok")
	assertBroadcasterLogRecord(t, httpRecs[1], "ERROR", "http", "Push", "error")
	assertBroadcasterLogRecord(t, httpRecs[2], "ERROR", "http", "Broadcast", "panic")
	assertBroadcasterLogRecord(t, httpRecs[3], "INFO", "http", "Broadcast", "ok")

	grpcRecs := parseServerLogs(t, &grpcBuf)
	require.Len(t, grpcRecs, 4)
	assertBroadcasterLogRecord(t, grpcRecs[0], "INFO", "grpc", "Push", "ok")
	assertBroadcasterLogRecord(t, grpcRecs[1], "ERROR", "grpc", "Multicast", "error")
	assertBroadcasterLogRecord(t, grpcRecs[2], "ERROR", "grpc", "Broadcast", "panic")
	assertBroadcasterLogRecord(t, grpcRecs[3], "INFO", "grpc", "Broadcast", "ok")
}
