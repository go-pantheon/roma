package logtest

import (
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/stretchr/testify/require"
)

func TestCaptureOmitsRecordTimeButKeepsBusinessValues(t *testing.T) {
	t.Parallel()

	capture := NewCapture()
	logger := capture.Logger()
	handler := logger.Handler()

	// Record time deliberately contains 43, 44, 45, and 101 so any raw timestamp
	// serialization triggers a deterministic false positive.
	ts := time.Date(2026, 12, 30, 2, 43, 44, 101_450_000, time.UTC)
	rec := slog.NewRecord(ts, slog.LevelWarn, "player directory update pending", 0)
	rec.AddAttrs(slog.String("kind", sli.ErrorOther))
	require.NoError(t, handler.Handle(t.Context(), rec))

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	AssertSummary(t, recs[0], raw, slog.LevelWarn, "player directory update pending", "", sli.ErrorOther)
	AssertNoForbidden(t, raw, "43", "44", "45", "101", `"time"`)

	// Real business attributes carrying 43 or 101 (even under key "time") must remain visible.
	leakCapture := NewCapture()
	leakHandler := leakCapture.Logger().Handler()
	leakRec := slog.NewRecord(ts, slog.LevelError, "use pack failed", 0)
	leakRec.AddAttrs(
		slog.String("kind", sli.ErrorOther),
		slog.Int64("version", 43),
		slog.String("error", "exceeds max 101"),
		slog.String("time", "44"),
	)
	require.NoError(t, leakHandler.Handle(t.Context(), leakRec))

	leakRecs, leakRaw := leakCapture.Snapshot()
	require.Len(t, leakRecs, 1, "raw logs:\n%s", leakRaw)
	require.Contains(t, leakRaw, `"version":43`)
	require.Contains(t, leakRaw, `"exceeds max 101"`)
	require.Contains(t, leakRaw, `"time":"44"`)
}
