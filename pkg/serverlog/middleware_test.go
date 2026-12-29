package serverlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testTransporter struct {
	transport.Transporter
	op string
}

func (t testTransporter) Kind() transport.Kind { return transport.KindGRPC }
func (t testTransporter) Operation() string    { return t.op }

type secretReq struct {
	Payload string
}

func parseRecords(t *testing.T, raw string) []map[string]any {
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

func assertStrictSummary(t *testing.T, rec map[string]any, level, msg, component, op string, code int64) {
	t.Helper()
	allowed := map[string]struct{}{
		"time": {}, "level": {}, "msg": {},
		"kind": {}, "component": {}, "operation": {}, "code": {}, "latency": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected attribute %q", k)
	}
	require.Equal(t, level, rec["level"])
	require.Equal(t, msg, rec["msg"])
	require.Equal(t, "server", rec["kind"])
	require.Equal(t, component, rec["component"])
	require.Equal(t, op, rec["operation"])
	require.EqualValues(t, code, rec["code"])
	lat, ok := rec["latency"].(float64)
	require.True(t, ok)
	require.GreaterOrEqual(t, lat, float64(0))
}

func TestRequestAndRecoveryStrictSummaryAndRedaction(t *testing.T) {
	t.Parallel()

	const (
		knownOp     = "/player.admin.storage.v1.StorageAdmin/AddItem"
		unknownOp   = "/custom/SENSITIVE-OP-PATH"
		reqMarker   = "SENSITIVE-REQ-MARKER-111"
		errMarker   = "SENSITIVE-ERR-MARKER-222"
		panicMarker = "SENSITIVE-PANIC-MARKER-333"
	)

	allowed := AllowOperations(knownOp)

	for _, tc := range []struct {
		name      string
		component string
		rawOp     string
		wantOp    string
		hasCtx    bool
	}{
		{"grpc known", ComponentGRPC, knownOp, knownOp, true},
		{"http known", ComponentHTTP, knownOp, knownOp, true},
		{"unregistered op", ComponentGRPC, unknownOp, OperationUnknown, true},
		{"missing transport", ComponentHTTP, "", OperationUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			chain := middleware.Chain(
				Recovery(logger, tc.component, allowed),
				Request(logger, tc.component, allowed),
			)

			ctx := t.Context()
			if tc.hasCtx {
				ctx = transport.NewServerContext(ctx, testTransporter{op: tc.rawOp})
			}

			// 1. Success -> 200 INFO.
			reply, err := chain(func(context.Context, any) (any, error) {
				return "ok", nil
			})(ctx, secretReq{Payload: reqMarker})
			require.NoError(t, err)
			require.Equal(t, "ok", reply)

			// 2. Unimplemented error -> 501 ERROR, original error preserved.
			unimpl := status.Error(codes.Unimplemented, errMarker)
			_, err = chain(func(context.Context, any) (any, error) {
				return nil, unimpl
			})(ctx, secretReq{Payload: reqMarker})
			require.ErrorIs(t, err, unimpl)

			// 3. Panic -> recovery.ErrUnknownRequest, 500 ERROR with panic message.
			_, err = chain(func(context.Context, any) (any, error) {
				panic(panicMarker)
			})(ctx, secretReq{Payload: reqMarker})
			require.ErrorIs(t, err, recovery.ErrUnknownRequest)

			// 4. Subsequent normal call recovers cleanly.
			reply, err = chain(func(context.Context, any) (any, error) {
				return "recovered", nil
			})(ctx, secretReq{Payload: reqMarker})
			require.NoError(t, err)
			require.Equal(t, "recovered", reply)

			raw := buf.String()
			for _, secret := range []string{reqMarker, errMarker, panicMarker, unknownOp, "goroutine ", "middleware_test.go"} {
				require.NotContains(t, raw, secret)
			}

			recs := parseRecords(t, raw)
			require.Len(t, recs, 4)
			assertStrictSummary(t, recs[0], "INFO", "server request", tc.component, tc.wantOp, 200)
			assertStrictSummary(t, recs[1], "ERROR", "server request", tc.component, tc.wantOp, 501)
			assertStrictSummary(t, recs[2], "ERROR", "panic recovered", tc.component, tc.wantOp, 500)
			assertStrictSummary(t, recs[3], "INFO", "server request", tc.component, tc.wantOp, 200)
		})
	}
}

func TestRemovingProtectionLeaksSensitiveData(t *testing.T) {
	t.Parallel()

	const (
		knownOp     = "/player.admin.storage.v1.StorageAdmin/AddItem"
		reqMarker   = "CONTROL-REQ-SECRET"
		errMarker   = "CONTROL-ERR-SECRET"
		panicMarker = "CONTROL-PANIC-SECRET"
	)

	allowed := AllowOperations(knownOp)
	ctx := transport.NewServerContext(t.Context(), testTransporter{op: knownOp})

	t.Run("removing_request_protection_leaks_args_and_error", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		chain := middleware.Chain(
			Recovery(logger, ComponentGRPC, allowed),
			logging.Server(logger),
		)
		_, err := chain(func(context.Context, any) (any, error) {
			return nil, errors.New(errMarker)
		})(ctx, secretReq{Payload: reqMarker})
		require.Error(t, err)
		require.Contains(t, buf.String(), reqMarker)
		require.Contains(t, buf.String(), errMarker)
	})

	t.Run("removing_recovery_protection_leaks_panic_and_stack", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		chain := middleware.Chain(
			recovery.Recovery(recovery.WithLogger(logger)),
			Request(logger, ComponentGRPC, allowed),
		)
		_, err := chain(func(context.Context, any) (any, error) {
			panic(panicMarker)
		})(ctx, secretReq{Payload: reqMarker})
		require.ErrorIs(t, err, recovery.ErrUnknownRequest)
		require.Contains(t, buf.String(), panicMarker)
		require.Contains(t, buf.String(), reqMarker)
		require.Contains(t, buf.String(), "goroutine ")
	})
}

func TestInvalidComponentPanicsWithoutLeakingInput(t *testing.T) {
	t.Parallel()

	const badSecret = "SECRET-COMPONENT"
	for _, fn := range []func(){
		func() { _ = Request(nil, badSecret, nil) },
		func() { _ = Recovery(nil, badSecret, nil) },
		func() { _ = Request(nil, "", nil) },
	} {
		var caught any
		func() {
			defer func() { caught = recover() }()
			fn()
		}()
		require.NotNil(t, caught)
		require.NotContains(t, caught, badSecret)
	}
}
