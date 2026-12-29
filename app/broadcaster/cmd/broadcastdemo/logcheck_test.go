package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBroadcastLogRedaction(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	require.NoError(t, checkBroadcastLogs(ctx, &out))
	require.Equal(t, "广播日志脱敏核对通过\n", out.String())
}

func TestBoundaryCapturesUnfilteredLogs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	require.NoError(t, boundary(ctx, &out))
	require.Contains(t, out.String(), "HTTP 与 gRPC 均拒绝非白名单来源和失权请求")
	require.Contains(t, out.String(), "排空期间拒绝新发布，在途广播确认 1 次")
}

func TestLogCaptureRejectsLeaksAndBadSchema(t *testing.T) {
	t.Parallel()

	wantOK := []wantLog{{role: "server", transport: "http", operation: "Broadcast", result: "ok"}}
	wantErr := []wantLog{{role: "server", transport: "grpc", operation: "Push", result: "error"}}
	wantPanic := []wantLog{{role: "server", transport: "grpc", operation: "Broadcast", result: "panic"}}

	t.Run("missing_record", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("wrong_message_like_kratos_default", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelInfo, "server request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "ok"),
			slog.Duration("duration", time.Millisecond),
		)
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("extra_attribute_or_sensitive_leak", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelError, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "grpc"),
			slog.String("operation", "Push"),
			slog.String("result", "error"),
			slog.Duration("duration", time.Millisecond),
			slog.String("error", logErrMarker),
		)
		require.Error(t, c.expect(wantErr, logForbiddenMarkers))
	})

	t.Run("invalid_enum_value", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "/broadcaster.service.push.v1.PushService/Broadcast"),
			slog.String("result", "ok"),
			slog.Duration("duration", time.Millisecond),
		)
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("non_duration_attribute", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "ok"),
			slog.Float64("duration", 0.001),
		)
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("negative_duration", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelError, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "grpc"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "panic"),
			slog.Duration("duration", -time.Millisecond),
		)
		require.Error(t, c.expect(wantPanic, logForbiddenMarkers))
	})

	t.Run("duplicate_attr_via_with_attrs", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().With(slog.String("role", "server")).LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "ok"),
			slog.Duration("duration", time.Millisecond),
		)
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("unexpected_group", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().WithGroup("req").LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "ok"),
			slog.Duration("duration", time.Millisecond),
		)
		require.Error(t, c.expect(wantOK, logForbiddenMarkers))
	})

	t.Run("wrong_level_for_error", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "grpc"),
			slog.String("operation", "Push"),
			slog.String("result", "error"),
			slog.Duration("duration", time.Millisecond),
		)
		require.Error(t, c.expect(wantErr, logForbiddenMarkers))
	})

	t.Run("valid_record_passes", func(t *testing.T) {
		t.Parallel()
		c := newLogCapture()
		c.logger().LogAttrs(t.Context(), slog.LevelInfo, "broadcast request",
			slog.String("role", "server"),
			slog.String("transport", "http"),
			slog.String("operation", "Broadcast"),
			slog.String("result", "ok"),
			slog.Duration("duration", 0),
		)
		require.NoError(t, c.expect(wantOK, logForbiddenMarkers))
	})
}
