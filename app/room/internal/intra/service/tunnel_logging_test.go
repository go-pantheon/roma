package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type tunnelLogCtxKey struct{}

type ctxInspectHandler struct {
	next slog.Handler
}

func (h *ctxInspectHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *ctxInspectHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := r.Clone()
	clean.Time = time.Time{}
	if v, ok := ctx.Value(tunnelLogCtxKey{}).(string); ok && v != "" {
		clean.AddAttrs(slog.String("leaked_ctx", v))
	}
	if uid := xcontext.UIDOrZero(ctx); uid != 0 {
		clean.AddAttrs(slog.Int64("leaked_uid", uid))
	}
	if oid := xcontext.OIDOrZero(ctx); oid != 0 {
		clean.AddAttrs(slog.Int64("leaked_oid", oid))
	}
	return h.next.Handle(ctx, clean)
}

func (h *ctxInspectHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ctxInspectHandler{next: h.next.WithAttrs(attrs)}
}

func (h *ctxInspectHandler) WithGroup(name string) slog.Handler {
	return &ctxInspectHandler{next: h.next.WithGroup(name)}
}

type tunnelSyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *tunnelSyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *tunnelSyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type panicDetailHandler struct {
	detailServer
	panicVal any
}

func (h *panicDetailHandler) RoomDetail(context.Context, *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	panic(h.panicVal)
}

type captureSendStream struct {
	intra.TunnelService_TunnelServer
	sent []*intra.TunnelResponse
}

func (s *captureSendStream) Send(resp *intra.TunnelResponse) error {
	s.sent = append(s.sent, resp)
	return nil
}

func parseTunnelJSONLogs(t *testing.T, raw string) []map[string]any {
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

func assertRoomTunnelFailSummary(t *testing.T, raw string, wantOp, wantKind string, forbidden []string) {
	t.Helper()
	recs := parseTunnelJSONLogs(t, raw)
	require.Len(t, recs, 1, "expected exactly 1 tunnel failure log record, got: %s", raw)
	rec := recs[0]

	allowed := map[string]struct{}{
		"level": {}, "msg": {}, "module": {}, "operation": {}, "kind": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected attribute %q in log record %v", k, rec)
	}
	require.Equal(t, "ERROR", rec["level"])
	require.Equal(t, "room request failed", rec["msg"])
	require.Equal(t, "room/intra/tunnel", rec["module"])
	require.Equal(t, wantOp, rec["operation"])
	require.Equal(t, wantKind, rec["kind"])

	for _, secret := range forbidden {
		require.NotContains(t, raw, secret, "log output leaked forbidden marker %q", secret)
	}
}

const (
	testTunnelUID = "987654"
	testTunnelOID = int64(888777)
)

func testTunnelContext(t *testing.T) context.Context {
	t.Helper()
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
		xcontext.CtxUID, testTunnelUID,
		xcontext.CtxOID, "888777",
		xcontext.CtxColor, profile.Color(),
		xcontext.CtxStatus, "1",
		xcontext.CtxSID, "77",
	))
	ctx = xcontext.TransferToServerContext(ctx)
	return context.WithValue(ctx, tunnelLogCtxKey{}, "ctx-secret-marker-999")
}

func newLoggingTunnel(t *testing.T, srv msg.RoomServiceServer) (*TunnelService, *tunnelSyncBuf, *prometheus.Registry) {
	t.Helper()
	uc, drain := biz.NewRoomUseCase(frameRepo{}, frameNode{})
	t.Cleanup(drain)

	buf := &tunnelSyncBuf{}
	logger := slog.New(&ctxInspectHandler{next: slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})})
	reg := prometheus.NewRegistry()
	svc := NewTunnelServiceWithSID(logger, services.NewRoomServices(srv), uc, startup.ServerID(77)).(*TunnelService)
	svc.sli = sli.NewRecorder(sli.ServiceRoom, reg)
	return svc, buf, reg
}

func makeDetailReq(t *testing.T, roomID int64) *intra.TunnelRequest {
	t.Helper()
	body, err := proto.Marshal(&msg.CSRoomDetail{RoomId: roomID})
	require.NoError(t, err)
	env := ownership.Binding(987654, "sess-secret-token", ownership.Token{
		Epoch: 2, BootID: "node", ActivationID: "act-secret",
	})
	env.DeadlineMs = time.Now().Add(10 * time.Second).UnixMilli()
	return &intra.TunnelRequest{
		Index:    17,
		Mod:      int32(mod.ModuleID_Room),
		Seq:      int32(seq.RoomSeq_RoomDetail),
		Obj:      roomID,
		ConnId:   88,
		Data:     body,
		Envelope: env,
	}
}

func TestRoomTunnelFailureLogsSanitized(t *testing.T) {
	t.Parallel()

	const (
		uidStr = testTunnelUID
		oidNum = testTunnelOID
		oidStr = "888777"
	)

	forbiddenBase := []string{
		uidStr, oidStr, "ctx-secret-marker-999", "sess-secret-token",
		"secret-err-payload", "panic-secret-value", "goroutine ", "tunnel_logging_test.go",
		"leaked_ctx", "leaked_uid", "leaked_oid",
	}

	t.Run("handler error logs safe summary and keeps reply and SLI", func(t *testing.T) {
		t.Parallel()
		errCases := []struct {
			name     string
			err      error
			wantKind string
		}{
			{
				name:     "unavailable",
				err:      status.Error(codes.Unavailable, "secret-err-payload uid=987654 oid=888777"),
				wantKind: sli.ErrorUnavailable,
			},
			{
				name:     "timeout",
				err:      context.DeadlineExceeded,
				wantKind: sli.ErrorTimeout,
			},
			{
				name:     "invalid",
				err:      status.Error(codes.InvalidArgument, "secret-err-payload bad arg"),
				wantKind: sli.ErrorInvalid,
			},
			{
				name:     "plain error",
				err:      errors.New("secret-err-payload raw store error oid=888777"),
				wantKind: sli.ErrorOther,
			},
		}

		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				svc, buf, reg := newLoggingTunnel(t, &errDetailHandler{err: tc.err})
				ctx := testTunnelContext(t)
				in := makeDetailReq(t, oidNum)

				binding, err := svc.uc.Bind(ctx, false, false)
				require.NoError(t, err)
				defer binding.Close()

				capStream := &captureSendStream{}
				rs := &roomStream{
					TunnelService_TunnelServer: capStream,
					binding:                    binding,
					identity:                   in.Envelope,
					oid:                        oidNum,
					deadline:                   time.Now().Add(10 * time.Second).UnixMilli(),
				}

				require.NoError(t, svc.execute(binding.Context(ctx), rs, in))

				assertRoomTunnelFailSummary(t, buf.String(), "room_detail", tc.wantKind, forbiddenBase)

				// Client reply preserved as SCServerUnexpectedErr.
				require.Len(t, capStream.sent, 1)
				reply := capStream.sent[0]
				require.Equal(t, int32(mod.ModuleID_System), reply.Mod)
				require.Equal(t, int32(seq.SystemSeq_ServerUnexpectedErr), reply.Seq)
				require.Equal(t, oidNum, reply.Obj)
				var unexpected msg.SCServerUnexpectedErr
				require.NoError(t, proto.Unmarshal(reply.Data, &unexpected))
				require.Equal(t, in.Mod, unexpected.Mod)
				require.Equal(t, in.Seq, unexpected.Seq)

				// SLI error metric preserved.
				require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{
					"service":     sli.ServiceRoom,
					"op":          "room_detail",
					"error_class": tc.wantKind,
				}))
			})
		}
	})

	t.Run("panic in handler logs safe summary without panic value or stack", func(t *testing.T) {
		t.Parallel()
		svc, buf, reg := newLoggingTunnel(t, &panicDetailHandler{panicVal: "panic-secret-value oid=888777"})
		ctx := testTunnelContext(t)
		in := makeDetailReq(t, oidNum)

		binding, err := svc.uc.Bind(ctx, false, false)
		require.NoError(t, err)
		defer binding.Close()

		capStream := &captureSendStream{}
		rs := &roomStream{
			TunnelService_TunnelServer: capStream,
			binding:                    binding,
			identity:                   in.Envelope,
			oid:                        oidNum,
			deadline:                   time.Now().Add(10 * time.Second).UnixMilli(),
		}

		require.NoError(t, svc.execute(binding.Context(ctx), rs, in))
		assertRoomTunnelFailSummary(t, buf.String(), "room_detail", sli.ErrorOther, forbiddenBase)
		require.Len(t, capStream.sent, 1)
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{
			"service":     sli.ServiceRoom,
			"op":          "room_detail",
			"error_class": sli.ErrorOther,
		}))
	})

	t.Run("unknown seq falls back to sli.OpOther without logging raw seq", func(t *testing.T) {
		t.Parallel()
		svc, buf, _ := newLoggingTunnel(t, detailServer{})
		ctx := testTunnelContext(t)
		in := &intra.TunnelRequest{
			Index: 31,
			Mod:   int32(mod.ModuleID_Room),
			Seq:   999991,
			Obj:   oidNum,
		}

		resp, handledErr, respErr := svc.handle(ctx, oidNum, in)
		require.NoError(t, respErr)
		require.NotNil(t, resp)
		require.Error(t, handledErr)

		forbidden := append(append([]string(nil), forbiddenBase...), "999991")
		assertRoomTunnelFailSummary(t, buf.String(), sli.OpOther, sli.ErrorOther, forbidden)
	})

	t.Run("obj mismatch logs invalid without leaking room ids", func(t *testing.T) {
		t.Parallel()
		svc, buf, _ := newLoggingTunnel(t, detailServer{})
		ctx := testTunnelContext(t)
		in := makeDetailReq(t, 444555)

		resp, handledErr, respErr := svc.handle(ctx, oidNum, in)
		require.NoError(t, respErr)
		require.NotNil(t, resp)
		require.Equal(t, codes.InvalidArgument, status.Code(handledErr))

		forbidden := append(append([]string(nil), forbiddenBase...), "444555")
		assertRoomTunnelFailSummary(t, buf.String(), "room_detail", sli.ErrorInvalid, forbidden)
	})

	t.Run("ErrReadBusy on RoomDetail does not emit error log and keeps rejection SLI", func(t *testing.T) {
		t.Parallel()
		svc, buf, reg := newLoggingTunnel(t, &errDetailHandler{err: space.ErrReadBusy})
		ctx := testTunnelContext(t)
		in := makeDetailReq(t, oidNum)

		binding, err := svc.uc.Bind(ctx, false, false)
		require.NoError(t, err)
		defer binding.Close()

		capStream := &captureSendStream{}
		rs := &roomStream{
			TunnelService_TunnelServer: capStream,
			binding:                    binding,
			identity:                   in.Envelope,
			oid:                        oidNum,
			deadline:                   time.Now().Add(10 * time.Second).UnixMilli(),
		}

		require.NoError(t, svc.execute(binding.Context(ctx), rs, in))
		require.Empty(t, strings.TrimSpace(buf.String()), "ErrReadBusy must not log room request failed")
		require.Len(t, capStream.sent, 1)
		var unexpected msg.SCServerUnexpectedErr
		require.NoError(t, proto.Unmarshal(capStream.sent[0].Data, &unexpected))
		require.Equal(t, "room_read_busy", unexpected.Msg)
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{
			"service": sli.ServiceRoom,
			"reason":  sli.ReasonReadBusy,
		}))
		require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_errors_total", nil))
	})

	t.Run("nil response classifies as internal fault and preserves error reply", func(t *testing.T) {
		t.Parallel()
		svc, buf, _ := newLoggingTunnel(t, detailServer{})
		in := makeDetailReq(t, oidNum)

		resp, handledErr, respErr := svc.handleResult(in, nil, nil)
		require.NoError(t, respErr)
		require.Equal(t, codes.Internal, status.Code(handledErr))
		require.Equal(t, sli.ErrorInternal, sli.ClassifyError(handledErr))
		assertRoomTunnelFailSummary(t, buf.String(), "room_detail", sli.ErrorInternal, forbiddenBase)

		reply, ok := resp.(*intra.TunnelResponse)
		require.True(t, ok)
		require.Equal(t, int32(mod.ModuleID_System), reply.Mod)
		require.Equal(t, int32(seq.SystemSeq_ServerUnexpectedErr), reply.Seq)
		var unexpected msg.SCServerUnexpectedErr
		require.NoError(t, proto.Unmarshal(reply.Data, &unexpected))
		require.Equal(t, in.Mod, unexpected.Mod)
		require.Equal(t, in.Seq, unexpected.Seq)
	})
}

func TestTunnelCaptureOmitsRecordTimeButRejectsTimeBusinessAttr(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 30, 2, 17, 18, 991_122_000, time.UTC)

	// Unmodified JSON handler serializes Record.Time containing 991122 (old false positive).
	rawBuf := &tunnelSyncBuf{}
	rawRec := slog.NewRecord(ts, slog.LevelError, "room request failed", 0)
	rawRec.AddAttrs(
		slog.String("module", "room/intra/tunnel"),
		slog.String("operation", "room_detail"),
		slog.String("kind", sli.ErrorOther),
	)
	require.NoError(t, slog.NewJSONHandler(rawBuf, nil).Handle(t.Context(), rawRec))
	require.Contains(t, rawBuf.String(), "991122")

	// Cloned-and-zeroed handler omits automatic Record.Time and passes allowlist.
	cleanBuf := &tunnelSyncBuf{}
	h := &ctxInspectHandler{next: slog.NewJSONHandler(cleanBuf, nil)}
	cleanRec := slog.NewRecord(ts, slog.LevelError, "room request failed", 0)
	cleanRec.AddAttrs(
		slog.String("module", "room/intra/tunnel"),
		slog.String("operation", "room_detail"),
		slog.String("kind", sli.ErrorOther),
	)
	require.NoError(t, h.Handle(t.Context(), cleanRec))
	assertRoomTunnelFailSummary(t, cleanBuf.String(), "room_detail", sli.ErrorOther, []string{"991122", `"time"`})

	// Explicit business attribute time=991122 remains visible and is rejected by allowlist.
	leakBuf := &tunnelSyncBuf{}
	leakH := &ctxInspectHandler{next: slog.NewJSONHandler(leakBuf, nil)}
	leakRec := slog.NewRecord(ts, slog.LevelError, "room request failed", 0)
	leakRec.AddAttrs(
		slog.String("module", "room/intra/tunnel"),
		slog.String("operation", "room_detail"),
		slog.String("kind", sli.ErrorOther),
		slog.String("time", "991122"),
	)
	require.NoError(t, leakH.Handle(t.Context(), leakRec))
	require.Contains(t, leakBuf.String(), `"time":"991122"`)
	leakRecs := parseTunnelJSONLogs(t, leakBuf.String())
	require.Len(t, leakRecs, 1)
	require.Equal(t, "991122", leakRecs[0]["time"])
	allowed := map[string]struct{}{"level": {}, "msg": {}, "module": {}, "operation": {}, "kind": {}}
	_, ok := allowed["time"]
	require.False(t, ok)
}
