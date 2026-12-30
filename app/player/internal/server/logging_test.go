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
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagereg "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/registry"
	storagesvc "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/service"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	intrareg "github.com/go-pantheon/roma/app/player/internal/intra/registry"
	intrasvc "github.com/go-pantheon/roma/app/player/internal/intra/service"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	gamedatav1 "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
	storagev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestMain(m *testing.M) {
	profile.Init("player-test", "dev", "local", 1, "v0.0.1", "player-0")
	os.Exit(m.Run())
}

type testNode struct{}

func (testNode) BootID() string                              { return "player-log-test" }
func (testNode) Valid() bool                                 { return true }
func (testNode) Retire()                                     {}
func (testNode) Alive(context.Context, string) (bool, error) { return true, nil }

type stubGamedataAdmin struct {
	gamedatav1.UnimplementedGamedataAdminServer
	mu       sync.Mutex
	err      error
	panicVal string
}

func (s *stubGamedataAdmin) set(err error, panicVal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
	s.panicVal = panicVal
}

func (s *stubGamedataAdmin) GetItemList(context.Context, *gamedatav1.GetItemListRequest) (*gamedatav1.GetItemListResponse, error) {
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
	return &gamedatav1.GetItemListResponse{}, nil
}

func (s *stubGamedataAdmin) GrpcRegister(srv *kgrpc.Server) {
	gamedatav1.RegisterGamedataAdminServer(srv, s)
}

func (s *stubGamedataAdmin) HttpRegister(srv *khttp.Server) {
	gamedatav1.RegisterGamedataAdminHTTPServer(srv, s)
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

func assertSummaryRecord(t *testing.T, rec map[string]any, level, msg, component, op string, code int64) {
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
	require.Equal(t, op, rec["operation"])
	require.EqualValues(t, code, rec["code"])
	lat, ok := rec["latency"].(float64)
	require.True(t, ok, "latency must be numeric seconds")
	require.GreaterOrEqual(t, lat, float64(0))
}

func TestPlayerServerSanitizedRequestAndRecoveryLogs(t *testing.T) {
	t.Parallel()

	const (
		uidMarker    = int64(987654321)
		itemIDMarker = int64(876543219)
		errMarker    = "PLAYER-ERR-SECRET-MARKER"
		panicMarker  = "PLAYER-PANIC-SECRET-MARKER"
	)

	forbidden := []string{
		"987654321", "876543219",
		errMarker, panicMarker,
		"StorageAdmin.AddItem is not implemented",
		"goroutine ", "logging_test.go", "stubGamedataAdmin",
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	stub := &stubGamedataAdmin{}
	admins := &registry.AdminRegistrars{
		Rgs: []registry.Registrar{
			stub,
			storagereg.NewStorageRegistrar(storagesvc.NewStorageAdmin()),
		},
	}

	gate := admission.New(testNode{})
	gate.Refresh(ctx, func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	var httpBuf, grpcBuf syncBuffer
	httpLogger := slog.New(slog.NewJSONHandler(&httpBuf, nil))
	grpcLogger := slog.New(slog.NewJSONHandler(&grpcBuf, nil))

	hs := NewHTTPServer(
		&conf.Server{Http: &conf.Server_HTTP{}},
		httpLogger, filter.NewHttpFilter(), admins, gate,
	)
	gs := NewGRPCServer(
		&conf.Server{Grpc: &conf.Server_GRPC{}},
		grpcLogger, filter.NewGrpcFilter(nil),
		&registry.ServiceRegistrars{}, admins, testNode{}, gate,
	)

	// --- HTTP checks ---
	doHTTP := func(method, path, body, role string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if role != "" {
			req.Header.Set(xcontext.CtxStatus, role)
		}
		w := httptest.NewRecorder()
		hs.ServeHTTP(w, req)
		return w.Code
	}

	// 1. Success.
	require.Equal(t, http.StatusOK, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "4"))
	// 2. Real AddItem rejection (501) with synthetic UID and item ID.
	require.Equal(t, http.StatusNotImplemented, doHTTP(http.MethodPost, "/admin/storage/items/add", `{"id":"987654321","items":{"876543219":"5"}}`, "4"))
	// 3. Synthetic business error.
	stub.set(errors.New(errMarker), "")
	require.Equal(t, http.StatusInternalServerError, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "4"))
	// 4. Synthetic panic recovery.
	stub.set(nil, panicMarker)
	require.Equal(t, http.StatusInternalServerError, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "4"))
	// 5. Post-panic recovery succeeds.
	stub.set(nil, "")
	require.Equal(t, http.StatusOK, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "4"))
	// 6. Non-internal caller rejected by filter (403).
	require.Equal(t, http.StatusForbidden, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "1"))

	// --- gRPC checks ---
	lis := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- gs.Serve(lis) }()
	defer func() {
		require.NoError(t, gs.Stop(ctx))
		require.NoError(t, <-done)
	}()

	cc, err := grpc.NewClient(
		"passthrough:///player-log-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(c context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(c)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	gdClient := gamedatav1.NewGamedataAdminClient(cc)
	stClient := storagev1.NewStorageAdminClient(cc)
	adminCtx := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "4")

	// 1. Success.
	_, err = gdClient.GetItemList(adminCtx, &gamedatav1.GetItemListRequest{})
	require.NoError(t, err)
	// 2. Real AddItem rejection (501 Unimplemented) with synthetic UID and item ID.
	_, err = stClient.AddItem(adminCtx, &storagev1.AddItemRequest{Id: uidMarker, Items: map[int64]uint64{itemIDMarker: 7}})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	// 3. Synthetic business error.
	stub.set(errors.New(errMarker), "")
	_, err = gdClient.GetItemList(adminCtx, &gamedatav1.GetItemListRequest{})
	require.Error(t, err)
	// 4. Synthetic panic recovery returns recovery.ErrUnknownRequest.
	stub.set(nil, panicMarker)
	_, err = gdClient.GetItemList(adminCtx, &gamedatav1.GetItemListRequest{})
	require.Equal(t, codes.Internal, status.Code(err))
	require.True(t, errors.Is(kerrors.FromError(err), recovery.ErrUnknownRequest))
	// 5. Post-panic recovery succeeds.
	stub.set(nil, "")
	_, err = gdClient.GetItemList(adminCtx, &gamedatav1.GetItemListRequest{})
	require.NoError(t, err)

	// Admission drain rejects before logging middleware (0 extra records).
	gate.BeginDrain()
	require.Equal(t, http.StatusServiceUnavailable, doHTTP(http.MethodGet, "/admin/gamedata/items/list", "", "4"))
	_, err = gdClient.GetItemList(adminCtx, &gamedatav1.GetItemListRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))

	for _, raw := range []string{httpBuf.String(), grpcBuf.String()} {
		for _, m := range forbidden {
			require.NotContains(t, raw, m)
		}
	}

	httpRecs := parseJSONLogs(t, httpBuf.String())
	require.Len(t, httpRecs, 6)
	assertSummaryRecord(t, httpRecs[0], "INFO", "server request", "http", gamedatav1.OperationGamedataAdminGetItemList, 200)
	assertSummaryRecord(t, httpRecs[1], "ERROR", "server request", "http", storagev1.OperationStorageAdminAddItem, 501)
	assertSummaryRecord(t, httpRecs[2], "ERROR", "server request", "http", gamedatav1.OperationGamedataAdminGetItemList, 500)
	assertSummaryRecord(t, httpRecs[3], "ERROR", "panic recovered", "http", gamedatav1.OperationGamedataAdminGetItemList, 500)
	assertSummaryRecord(t, httpRecs[4], "INFO", "server request", "http", gamedatav1.OperationGamedataAdminGetItemList, 200)
	assertSummaryRecord(t, httpRecs[5], "ERROR", "server request", "http", gamedatav1.OperationGamedataAdminGetItemList, 403)

	grpcRecs := parseJSONLogs(t, grpcBuf.String())
	require.Len(t, grpcRecs, 5)
	assertSummaryRecord(t, grpcRecs[0], "INFO", "server request", "grpc", gamedatav1.GamedataAdmin_GetItemList_FullMethodName, 200)
	assertSummaryRecord(t, grpcRecs[1], "ERROR", "server request", "grpc", storagev1.StorageAdmin_AddItem_FullMethodName, 501)
	assertSummaryRecord(t, grpcRecs[2], "ERROR", "server request", "grpc", gamedatav1.GamedataAdmin_GetItemList_FullMethodName, 500)
	assertSummaryRecord(t, grpcRecs[3], "ERROR", "panic recovered", "grpc", gamedatav1.GamedataAdmin_GetItemList_FullMethodName, 500)
	assertSummaryRecord(t, grpcRecs[4], "INFO", "server request", "grpc", gamedatav1.GamedataAdmin_GetItemList_FullMethodName, 200)
}

type logTestProfileReader struct {
	mu       sync.Mutex
	name     string
	err      error
	panicVal string
}

func (r *logTestProfileReader) set(name string, err error, panicVal string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.name, r.err, r.panicVal = name, err, panicVal
}

func (r *logTestProfileReader) ReadCommittedName(context.Context, int64) (string, error) {
	r.mu.Lock()
	name, err, panicVal := r.name, r.err, r.panicVal
	r.mu.Unlock()
	if panicVal != "" {
		panic(panicVal)
	}
	return name, err
}

func TestPlayerCrossServerProfileSanitizedLogs(t *testing.T) {
	t.Parallel()

	const (
		uidStr      = "912345678"
		nickMarker  = "SECRET-CROSS-NICKNAME"
		refMarker   = "SECRET-GATE-REFERER"
		errMarker   = "CROSS-PROFILE-DB-SECRET"
		panicMarker = "CROSS-PROFILE-PANIC-SECRET"
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	reader := &logTestProfileReader{}
	sources, err := crossprofile.NewProfileSources(startup.ServerID(7), true, []int64{1})
	require.NoError(t, err)
	profileSvc, err := intrasvc.NewCrossServerProfileService(reader, sources)
	require.NoError(t, err)

	gate := admission.New(testNode{})
	gate.Refresh(ctx, func(context.Context) error { return nil })

	var grpcBuf syncBuffer
	grpcLogger := slog.New(slog.NewJSONHandler(&grpcBuf, nil))
	gs := NewGRPCServer(
		&conf.Server{Grpc: &conf.Server_GRPC{}},
		grpcLogger,
		filter.NewGrpcFilter(nil),
		&registry.ServiceRegistrars{Rgs: []registry.Registrar{intrareg.NewCrossServerProfileRegistrar(profileSvc)}},
		&registry.AdminRegistrars{},
		testNode{},
		gate,
	)
	lis := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() { done <- gs.Serve(lis) }()
	defer func() {
		require.NoError(t, gs.Stop(ctx))
		require.NoError(t, <-done)
	}()

	cc, err := grpc.NewClient(
		"passthrough:///player-cross-log-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(c context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(c)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	client := intrav1.NewCrossServerProfileServiceClient(cc)
	gateCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "local",
		xcontext.CtxReferer, refMarker,
	))

	// 1. Success.
	reader.set(nickMarker, nil, "")
	resp, err := client.ReadCrossServerSelfProfile(gateCtx, &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.NoError(t, err)
	require.Equal(t, nickMarker, resp.GetName())

	// 2. DB error -> Unavailable, zero secret leak.
	reader.set("", errors.New(errMarker), "")
	_, err = client.ReadCrossServerSelfProfile(gateCtx, &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.Equal(t, codes.Unavailable, status.Code(err))

	// 3. Panic recovery -> Internal, zero secret leak.
	reader.set("", nil, panicMarker)
	_, err = client.ReadCrossServerSelfProfile(gateCtx, &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.Equal(t, codes.Internal, status.Code(err))

	rawLogs := grpcBuf.String()
	for _, forbidden := range []string{uidStr, nickMarker, refMarker, errMarker, panicMarker, "goroutine ", "logging_test.go"} {
		require.NotContains(t, rawLogs, forbidden)
	}
	recs := parseJSONLogs(t, rawLogs)
	require.Len(t, recs, 3)
	op := intrav1.CrossServerProfileService_ReadCrossServerSelfProfile_FullMethodName
	assertSummaryRecord(t, recs[0], "INFO", "server request", "grpc", op, 200)
	assertSummaryRecord(t, recs[1], "ERROR", "server request", "grpc", op, 503)
	assertSummaryRecord(t, recs[2], "ERROR", "panic recovered", "grpc", op, 500)
}
