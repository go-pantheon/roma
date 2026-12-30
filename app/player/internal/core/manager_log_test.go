package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type managerLogCapture struct {
	slog.Handler
	mu              sync.Mutex
	buf             bytes.Buffer
	sawRequestIdent bool
}

func newManagerLogCapture() (*slog.Logger, *managerLogCapture) {
	c := &managerLogCapture{}
	c.Handler = slog.NewJSONHandler(&c.buf, nil)
	return slog.New(c), c
}

func (c *managerLogCapture) Handle(ctx context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	clean := r.Clone()
	clean.Time = time.Time{}
	if ctx != nil && (xcontext.UIDOrZero(ctx) != 0 || xcontext.OIDOrZero(ctx) != 0 || xcontext.GateReferer(ctx) != "") {
		c.sawRequestIdent = true
	}
	return c.Handler.Handle(ctx, clean)
}

func (c *managerLogCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &managerLogCapture{Handler: c.Handler.WithAttrs(attrs)}
}

func (c *managerLogCapture) WithGroup(name string) slog.Handler {
	return &managerLogCapture{Handler: c.Handler.WithGroup(name)}
}

func (c *managerLogCapture) raw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *managerLogCapture) records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(c.raw())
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

func TestStopManagerFailedLogRedaction(t *testing.T) {
	t.Parallel()

	const (
		uid        int64 = 987654321
		uidStr           = "987654321"
		referer          = "10.0.1.33:9100#987654321"
		secretMark       = "SYNTHETIC-STOP-MANAGER-SECRET"
	)

	gateForUID := func(ctx context.Context) context.Context {
		return xcontext.AppendToServerContext(
			ctx,
			xcontext.CtxStatus, "1",
			xcontext.CtxUID, uidStr,
			xcontext.CtxOID, uidStr,
			xcontext.CtxSID, "1",
			xcontext.CtxGateReferer, referer,
		)
	}

	docForUID := func(t *testing.T) *pausedUser {
		t.Helper()
		doc := committedPlayer(t)
		doc["id"] = uid
		return &pausedUser{doc: doc}
	}

	cases := []struct {
		name     string
		failure  error
		wantKind string
	}{
		{
			name:     "timeout failure",
			failure:  fmt.Errorf("%s-timeout: %w", secretMark, context.DeadlineExceeded),
			wantKind: sli.ErrorTimeout,
		},
		{
			name:     "unavailable failure",
			failure:  status.Error(codes.Unavailable, secretMark+"-unavailable"),
			wantKind: sli.ErrorUnavailable,
		},
		{
			name:     "unknown stacked error",
			failure:  pkgerrors.Errorf("%s-unknown", secretMark),
			wantKind: sli.ErrorOther,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				logger, capLog := newManagerLogCapture()
				r := docForUID(t)
				r.failure = tc.failure
				m, stop := NewManager(logger, &r.node, domain.NewUserDomain(r))

				s, err := m.Connect(gateForUID(t.Context()), uid, NewResponser(mockSendFunc))
				require.NoError(t, err)
				require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
					c.Changed()
					return nil
				}))

				stop()

				report := m.DrainReport()
				require.True(t, report.Complete)
				require.Zero(t, report.Pending)
				require.ErrorIs(t, report.First, tc.failure)

				require.False(t, capLog.sawRequestIdent)
				raw := capLog.raw()
				for _, forbidden := range []string{uidStr, referer, secretMark, "goroutine", "manager_log_test.go", `"uid"`, `"error"`} {
					require.NotContains(t, raw, forbidden)
				}

				recs := capLog.records(t)
				require.Len(t, recs, 2)

				allowed := map[string]struct{}{"level": {}, "msg": {}, "kind": {}}
				for _, rec := range recs {
					for k := range rec {
						_, ok := allowed[k]
						require.True(t, ok, "unexpected log attribute %q", k)
					}
				}
				require.Equal(t, "WARN", recs[0]["level"])
				require.Equal(t, "player stopped", recs[0]["msg"])
				require.Equal(t, tc.wantKind, recs[0]["kind"])

				require.Equal(t, "ERROR", recs[1]["level"])
				require.Equal(t, "stop manager failed", recs[1]["msg"])
				require.Equal(t, tc.wantKind, recs[1]["kind"])
			})
		})
	}

	t.Run("normal stop emits no error log", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			logger, capLog := newManagerLogCapture()
			r := docForUID(t)
			m, stop := NewManager(logger, &r.node, domain.NewUserDomain(r))

			s, err := m.Connect(gateForUID(t.Context()), uid, NewResponser(mockSendFunc))
			require.NoError(t, err)
			require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
				c.Changed()
				return nil
			}))

			stop()

			report := m.DrainReport()
			require.True(t, report.Complete)
			require.Zero(t, report.Pending)
			require.NoError(t, report.First)
			require.Empty(t, capLog.records(t))
		})
	})
}

func TestManagerCaptureOmitsRecordTimeButRejectsTimeBusinessAttr(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 30, 2, 17, 18, 991_122_000, time.UTC)

	// Unmodified JSON handler serializes Record.Time containing 991122 (old false positive).
	var rawBuf bytes.Buffer
	rawRec := slog.NewRecord(ts, slog.LevelError, "stop manager failed", 0)
	rawRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, slog.NewJSONHandler(&rawBuf, nil).Handle(t.Context(), rawRec))
	require.Contains(t, rawBuf.String(), "991122")

	// Cloned-and-zeroed handler omits automatic Record.Time and passes allowlist.
	logger, capLog := newManagerLogCapture()
	cleanRec := slog.NewRecord(ts, slog.LevelError, "stop manager failed", 0)
	cleanRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, logger.Handler().Handle(t.Context(), cleanRec))
	require.NotContains(t, capLog.raw(), "991122")
	require.NotContains(t, capLog.raw(), `"time"`)
	recs := capLog.records(t)
	require.Len(t, recs, 1)
	allowed := map[string]struct{}{"level": {}, "msg": {}, "kind": {}}
	for k := range recs[0] {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected log attribute %q", k)
	}
	require.Equal(t, "ERROR", recs[0]["level"])
	require.Equal(t, "stop manager failed", recs[0]["msg"])
	require.Equal(t, sli.ErrorTimeout, recs[0]["kind"])

	// Explicit business attribute time=991122 remains visible and is rejected by allowlist.
	leakLogger, leakCap := newManagerLogCapture()
	leakRec := slog.NewRecord(ts, slog.LevelError, "stop manager failed", 0)
	leakRec.AddAttrs(slog.String("kind", sli.ErrorTimeout), slog.String("time", "991122"))
	require.NoError(t, leakLogger.Handler().Handle(t.Context(), leakRec))
	require.Contains(t, leakCap.raw(), `"time":"991122"`)
	leakRecs := leakCap.records(t)
	require.Len(t, leakRecs, 1)
	require.Equal(t, "991122", leakRecs[0]["time"])
	_, ok := allowed["time"]
	require.False(t, ok)
}
