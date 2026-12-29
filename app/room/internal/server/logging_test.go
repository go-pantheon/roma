package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	adminreg "github.com/go-pantheon/roma/app/room/internal/app/room/admin/registry"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/intra/filter"
	"github.com/go-pantheon/roma/app/room/internal/server/registry"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestMain(m *testing.M) {
	profile.Init("room-test", "dev", "local", 1, "v0.0.1", "room-0")
	os.Exit(m.Run())
}

type testNode struct{}

func (testNode) BootID() string                              { return "room-log-test" }
func (testNode) Valid() bool                                 { return true }
func (testNode) Retire()                                     {}
func (testNode) Alive(context.Context, string) (bool, error) { return true, nil }

type stubRoomAdmin struct {
	adminv1.UnimplementedRoomAdminServer
	mu       sync.Mutex
	err      error
	panicVal string
}

func (s *stubRoomAdmin) set(err error, panicVal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
	s.panicVal = panicVal
}

func (s *stubRoomAdmin) GetById(context.Context, *adminv1.GetByIdRequest) (*adminv1.GetByIdResponse, error) {
	s.mu.Lock()
	err := s.err
	panicVal := s.panicVal
	s.mu.Unlock()
	if panicVal != "" {
		panic(panicVal)
	}
	if err != nil {
		return nil, err
	}
	return &adminv1.GetByIdResponse{}, nil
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

func parseJSONLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		out = append(out, rec)
	}
	return out
}

func assertRoomSummaryRecord(t *testing.T, rec map[string]any, level, msg, component string, code int64) {
	t.Helper()
	allowed := map[string]struct{}{
		"time": {}, "level": {}, "msg": {},
		"kind": {}, "component": {}, "operation": {}, "code": {}, "latency": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected log attribute %q in %v", k, rec)
	}
	require.Equal(t, level, rec["level"])
	require.Equal(t, msg, rec["msg"])
	require.Equal(t, "server", rec["kind"])
	require.Equal(t, component, rec["component"])
	require.Equal(t, adminv1.RoomAdmin_GetById_FullMethodName, rec["operation"])
	require.EqualValues(t, code, rec["code"])
	lat, ok := rec["latency"].(float64)
	require.True(t, ok, "latency must be numeric seconds")
	require.GreaterOrEqual(t, lat, float64(0))
}

func TestRoomServerSanitizedRequestAndRecoveryLogs(t *testing.T) {
	t.Parallel()

	const (
		roomIDMarker = int64(975312468)
		errMarker    = "ROOM-ERR-SECRET-MARKER"
		panicMarker  = "ROOM-PANIC-SECRET-MARKER"
	)

	forbidden := []string{
		"975312468", errMarker, panicMarker,
		"room admin read requires an internal caller",
		"goroutine ", "logging_test.go", "stubRoomAdmin",
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	stub := &stubRoomAdmin{}
	admins := registry.NewAdminRegistrars(adminreg.NewRoomRegistrar(stub))
	gate := admission.New(testNode{})
	gate.Refresh(ctx, func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	var httpBuf, grpcBuf syncBuffer
	httpLogger := slog.New(slog.NewJSONHandler(&httpBuf, nil))
	grpcLogger := slog.New(slog.NewJSONHandler(&grpcBuf, nil))

	hs := NewHTTPServer(
		&conf.Server{Http: &conf.Server_HTTP{}},
		httpLogger, filter.NewHttpFilter(),
		&registry.ServiceRegistrars{}, admins, gate,
	)
	gs := NewGRPCServer(
		&conf.Server{Grpc: &conf.Server_GRPC{}},
		grpcLogger, filter.NewGrpcFilter(),
		&registry.ServiceRegistrars{}, admins, testNode{}, gate,
	)

	// --- HTTP checks ---
	doHTTP := func(role string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/rooms/975312468", nil)
		if role != "" {
			req.Header.Set(xcontext.CtxStatus, role)
		}
		w := httptest.NewRecorder()
		hs.ServeHTTP(w, req)
		return w.Code
	}

	require.Equal(t, http.StatusOK, doHTTP("4"))
	require.Equal(t, http.StatusForbidden, doHTTP("1"))
	stub.set(status.Error(codes.Internal, errMarker), "")
	require.Equal(t, http.StatusInternalServerError, doHTTP("4"))
	stub.set(nil, panicMarker)
	require.Equal(t, http.StatusInternalServerError, doHTTP("4"))
	stub.set(nil, "")
	require.Equal(t, http.StatusOK, doHTTP("4"))

	// --- gRPC checks ---
	lis := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- gs.Serve(lis) }()
	defer func() {
		require.NoError(t, gs.Stop(ctx))
		require.NoError(t, <-done)
	}()

	cc, err := grpc.NewClient(
		"passthrough:///room-log-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(c context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(c)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	client := adminv1.NewRoomAdminClient(cc)
	adminCtx := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "4")
	guestCtx := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "1")

	_, err = client.GetById(adminCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.NoError(t, err)
	_, err = client.GetById(guestCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	stub.set(status.Error(codes.Internal, errMarker), "")
	_, err = client.GetById(adminCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.Equal(t, codes.Internal, status.Code(err))
	stub.set(nil, panicMarker)
	_, err = client.GetById(adminCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.Equal(t, codes.Internal, status.Code(err))
	require.True(t, errors.Is(kerrors.FromError(err), recovery.ErrUnknownRequest))
	stub.set(nil, "")
	_, err = client.GetById(adminCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.NoError(t, err)

	// Admission drain rejects before logging middleware (0 extra records).
	gate.BeginDrain()
	require.Equal(t, http.StatusServiceUnavailable, doHTTP("4"))
	_, err = client.GetById(adminCtx, &adminv1.GetByIdRequest{Id: roomIDMarker})
	require.Equal(t, codes.Unavailable, status.Code(err))

	for _, raw := range []string{httpBuf.String(), grpcBuf.String()} {
		for _, m := range forbidden {
			require.NotContains(t, raw, m)
		}
	}

	httpRecs := parseJSONLogs(t, httpBuf.String())
	require.Len(t, httpRecs, 5)
	assertRoomSummaryRecord(t, httpRecs[0], "INFO", "server request", "http", 200)
	assertRoomSummaryRecord(t, httpRecs[1], "ERROR", "server request", "http", 403)
	assertRoomSummaryRecord(t, httpRecs[2], "ERROR", "server request", "http", 500)
	assertRoomSummaryRecord(t, httpRecs[3], "ERROR", "panic recovered", "http", 500)
	assertRoomSummaryRecord(t, httpRecs[4], "INFO", "server request", "http", 200)

	grpcRecs := parseJSONLogs(t, grpcBuf.String())
	require.Len(t, grpcRecs, 5)
	assertRoomSummaryRecord(t, grpcRecs[0], "INFO", "server request", "grpc", 200)
	assertRoomSummaryRecord(t, grpcRecs[1], "ERROR", "server request", "grpc", 403)
	assertRoomSummaryRecord(t, grpcRecs[2], "ERROR", "server request", "grpc", 500)
	assertRoomSummaryRecord(t, grpcRecs[3], "ERROR", "panic recovered", "grpc", 500)
	assertRoomSummaryRecord(t, grpcRecs[4], "INFO", "server request", "grpc", 200)
}
