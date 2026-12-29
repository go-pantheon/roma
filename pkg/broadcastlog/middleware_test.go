package broadcastlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/stretchr/testify/require"
)

type testTransporter struct {
	transport.Transporter
	op string
}

func (t testTransporter) Operation() string { return t.op }

func parseLogRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()

	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		records = append(records, rec)
	}
	return records
}

func assertStrictRecord(t *testing.T, rec map[string]any, level, role, transportName, op, result string) {
	t.Helper()

	allowed := map[string]struct{}{
		"time": {}, "level": {}, "msg": {},
		"role": {}, "transport": {}, "operation": {}, "result": {}, "duration": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected log attribute %q", k)
	}
	require.Equal(t, level, rec["level"])
	require.Equal(t, "broadcast request", rec["msg"])
	require.Equal(t, role, rec["role"])
	require.Equal(t, transportName, rec["transport"])
	require.Equal(t, op, rec["operation"])
	require.Equal(t, result, rec["result"])
	dur, ok := rec["duration"].(float64)
	require.True(t, ok, "duration must be numeric slog.Duration")
	require.GreaterOrEqual(t, dur, float64(0))
}

func TestRequestAndRecoveryStrictSchemaAndRedaction(t *testing.T) {
	t.Parallel()

	const (
		reqMarker   = "SENSITIVE-REQ-PAYLOAD-999"
		errMarker   = "SENSITIVE-ERR-DETAIL-888"
		panicMarker = "SENSITIVE-PANIC-SECRET-777"
		opMarker    = "SENSITIVE-CUSTOM-OP-666"
	)

	cases := []struct {
		name      string
		role      string
		transport string
		rawOp     string
		wantOp    string
		ctxWrap   func(context.Context, transport.Transporter) context.Context
	}{
		{"server http push", RoleServer, TransportHTTP, v1.PushService_Push_FullMethodName, "Push", transport.NewServerContext},
		{"server grpc multicast", RoleServer, TransportGRPC, v1.PushService_Multicast_FullMethodName, "Multicast", transport.NewServerContext},
		{"client grpc broadcast", RoleClient, TransportGRPC, v1.PushService_Broadcast_FullMethodName, "Broadcast", transport.NewClientContext},
		{"unknown custom op", RoleServer, TransportGRPC, "/custom/" + opMarker, "unknown", transport.NewServerContext},
		{"missing transport", RoleClient, TransportGRPC, "", "unknown", nil},
		{"wrong side context", RoleClient, TransportGRPC, v1.PushService_Push_FullMethodName, "unknown", transport.NewServerContext},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			chain := middleware.Chain(
				Recovery(logger, tc.role, tc.transport),
				Request(logger, tc.role, tc.transport),
			)

			ctx := t.Context()
			if tc.ctxWrap != nil {
				ctx = tc.ctxWrap(ctx, testTransporter{op: tc.rawOp})
			}

			// 1. Success path.
			reply, err := chain(func(context.Context, any) (any, error) {
				return "reply-ok", nil
			})(ctx, &v1.BroadcastRequest{Color: reqMarker, Sid: 42})
			require.NoError(t, err)
			require.Equal(t, "reply-ok", reply)

			// 2. Business error path preserves original error chain.
			sentinel := errors.New(errMarker)
			_, err = chain(func(context.Context, any) (any, error) {
				return nil, sentinel
			})(ctx, &v1.BroadcastRequest{Color: reqMarker})
			require.ErrorIs(t, err, sentinel)

			// 3. Panic path recovers to recovery.ErrUnknownRequest with a single panic record.
			_, err = chain(func(context.Context, any) (any, error) {
				panic(panicMarker)
			})(ctx, &v1.BroadcastRequest{Color: reqMarker})
			require.ErrorIs(t, err, recovery.ErrUnknownRequest)

			// 4. Subsequent normal call works cleanly after panic.
			reply, err = chain(func(context.Context, any) (any, error) {
				return "after-panic", nil
			})(ctx, &v1.BroadcastRequest{Color: reqMarker})
			require.NoError(t, err)
			require.Equal(t, "after-panic", reply)

			raw := buf.String()
			for _, marker := range []string{reqMarker, errMarker, panicMarker, opMarker, "goroutine", "middleware_test.go"} {
				require.NotContains(t, raw, marker)
			}

			records := parseLogRecords(t, &buf)
			require.Len(t, records, 4)
			assertStrictRecord(t, records[0], "INFO", tc.role, tc.transport, tc.wantOp, "ok")
			assertStrictRecord(t, records[1], "ERROR", tc.role, tc.transport, tc.wantOp, "error")
			assertStrictRecord(t, records[2], "ERROR", tc.role, tc.transport, tc.wantOp, "panic")
			assertStrictRecord(t, records[3], "INFO", tc.role, tc.transport, tc.wantOp, "ok")
		})
	}
}

func TestInvalidRoleOrTransportPanicsWithoutLeakingInput(t *testing.T) {
	t.Parallel()

	const badSecret = "CUSTOM-SECRET-ROLE-OR-TRANSPORT"

	for _, fn := range []func(){
		func() { _ = Recovery(nil, badSecret, TransportGRPC) },
		func() { _ = Recovery(nil, RoleServer, badSecret) },
		func() { _ = Request(nil, badSecret, TransportHTTP) },
		func() { _ = Request(nil, RoleClient, badSecret) },
		func() { _ = Request(nil, "", TransportGRPC) },
		func() { _ = Recovery(nil, RoleServer, "") },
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
