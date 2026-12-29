package life

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type logCaptureHandler struct {
	slog.Handler
	mu              sync.Mutex
	buf             bytes.Buffer
	sawRequestIdent bool
}

func newLogCapture() (*slog.Logger, *logCaptureHandler) {
	c := &logCaptureHandler{}
	c.Handler = slog.NewJSONHandler(&c.buf, nil)
	return slog.New(c), c
}

func (c *logCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	clean := r.Clone()
	clean.Time = time.Time{}
	if ctx != nil && (xcontext.UIDOrZero(ctx) != 0 || xcontext.OIDOrZero(ctx) != 0 || xcontext.GateReferer(ctx) != "") {
		c.sawRequestIdent = true
	}
	return c.Handler.Handle(ctx, clean)
}

func (c *logCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logCaptureHandler{Handler: c.Handler.WithAttrs(attrs)}
}

func (c *logCaptureHandler) WithGroup(name string) slog.Handler {
	return &logCaptureHandler{Handler: c.Handler.WithGroup(name)}
}

func (c *logCaptureHandler) raw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *logCaptureHandler) records(t *testing.T) []map[string]any {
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

func assertSanitizedLogRecord(t *testing.T, rec map[string]any, wantLevel, wantMsg, wantKind string) {
	t.Helper()
	allowed := map[string]struct{}{
		"level": {}, "msg": {}, "kind": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected log attribute %q", k)
	}
	require.Equal(t, wantLevel, rec["level"])
	require.Equal(t, wantMsg, rec["msg"])
	require.Equal(t, wantKind, rec["kind"])
}

func TestWorkerEventFailureLogRedactionAndDirtyPreservation(t *testing.T) {
	t.Parallel()

	const (
		uid       int64 = 987654321
		uidStr          = "987654321"
		referer         = "10.0.1.31:9100#987654321"
		errSecret       = "SYNTHETIC-WORKER-EVENT-SECRET"
	)

	synctest.Test(t, func(t *testing.T) {
		logger, capLog := newLogCapture()
		p := newContractPlayer(uid)
		node := new(retirementNode)
		m, stop := NewManager(logger, node, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) {
			return p, false, nil
		})
		defer func() { require.NoError(t, stop()) }()

		ctx := xcontext.AppendToServerContext(
			t.Context(),
			xcontext.CtxStatus, "1",
			xcontext.CtxUID, uidStr,
			xcontext.CtxOID, uidStr,
			xcontext.CtxGateReferer, referer,
		)
		s, err := m.Connect(ctx, uid, NewResponser(nil, nil))
		require.NoError(t, err)

		// Synchronous Call error must preserve original error chain and not emit async event warning.
		syncSentinel := errors.New(errSecret + "-sync")
		err = s.Call(func(Context, *ownership.Window) error { return syncSentinel })
		require.ErrorIs(t, err, syncSentinel)
		require.Empty(t, capLog.records(t))

		// Async emitted events cover multiple error kinds + dirty preservation on failure.
		asyncCases := []struct {
			err      error
			wantKind string
			mutate   string
		}{
			{pkgerrors.Errorf("%s-stack", errSecret), sli.ErrorOther, "dirty-kept-after-err"},
			{status.Error(codes.InvalidArgument, errSecret+"-invalid"), sli.ErrorInvalid, ""},
			{fmt.Errorf("%s-timeout: %w", errSecret, context.DeadlineExceeded), sli.ErrorTimeout, ""},
			{fmt.Errorf("%s-fenced: %w", errSecret, ownership.ErrFenced), sli.ErrorUnavailable, ""},
		}
		for _, tc := range asyncCases {
			err = s.Call(func(c Context, _ *ownership.Window) error {
				return c.EmitEventFunc(func(ec Context) error {
					if tc.mutate != "" {
						st := ec.UnsafeObject().(*contractState)
						st.items = append(st.items, tc.mutate)
						ec.Changed()
					}
					return tc.err
				})
			})
			require.NoError(t, err)
		}
		synctest.Wait()

		// Clean stop persists the dirty mutation from the failed async event and emits no stop error log.
		require.NoError(t, stop())
		require.Equal(t, [][]string{{"dirty-kept-after-err"}}, p.saved)
		require.Equal(t, []string{"save", "release"}, p.events)

		require.False(t, capLog.sawRequestIdent)
		raw := capLog.raw()
		for _, forbidden := range []string{uidStr, referer, errSecret, "goroutine", "worker_log_test.go"} {
			require.NotContains(t, raw, forbidden)
		}

		recs := capLog.records(t)
		require.Len(t, recs, len(asyncCases))
		for i, tc := range asyncCases {
			assertSanitizedLogRecord(t, recs[i], "WARN", "player event failed", tc.wantKind)
		}
	})
}

func TestWorkerStoppedLogRedactionAndErrorChainPreservation(t *testing.T) {
	t.Parallel()

	const (
		uid        int64 = 876543219
		uidStr           = "876543219"
		referer          = "10.0.1.32:9100#876543219"
		secretMark       = "SYNTHETIC-WORKER-STOP-SECRET"
	)

	cases := []struct {
		name         string
		setup        func(p *contractPlayer) (func(Context) error, error)
		wantKind     string
		expectRetire bool
		expectPanic  bool
	}{
		{
			name: "save timeout on drain",
			setup: func(p *contractPlayer) (func(Context) error, error) {
				sentinel := fmt.Errorf("%s-save: %w", secretMark, context.DeadlineExceeded)
				p.saveErr = sentinel
				return func(c Context) error {
					c.Changed()
					return nil
				}, sentinel
			},
			wantKind:     sli.ErrorTimeout,
			expectRetire: true,
		},
		{
			name: "unavailable on release",
			setup: func(p *contractPlayer) (func(Context) error, error) {
				sentinel := status.Error(codes.Unavailable, secretMark+"-release")
				p.releaseErr = sentinel
				return func(Context) error { return nil }, sentinel
			},
			wantKind:     sli.ErrorUnavailable,
			expectRetire: true,
		},
		{
			name: "fenced on release",
			setup: func(p *contractPlayer) (func(Context) error, error) {
				sentinel := fmt.Errorf("%s-fenced: %w", secretMark, ownership.ErrFenced)
				p.releaseErr = sentinel
				return func(Context) error { return nil }, sentinel
			},
			wantKind:     sli.ErrorUnavailable,
			expectRetire: false,
		},
		{
			name: "panic inside event loop",
			setup: func(*contractPlayer) (func(Context) error, error) {
				return func(Context) error {
					panic(secretMark + "-panic")
				}, nil
			},
			wantKind:     sli.ErrorOther,
			expectRetire: true,
			expectPanic:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				logger, capLog := newLogCapture()
				p := newContractPlayer(uid)
				node := new(retirementNode)
				m, stop := NewManager(logger, node, NewContext, func(context.Context, int64, bool) (Persistent, bool, error) {
					return p, false, nil
				})

				ctx := xcontext.AppendToServerContext(
					t.Context(),
					xcontext.CtxStatus, "1",
					xcontext.CtxUID, uidStr,
					xcontext.CtxOID, uidStr,
					xcontext.CtxGateReferer, referer,
				)
				s, err := m.Connect(ctx, uid, NewResponser(nil, nil))
				require.NoError(t, err)

				fn, wantErr := tc.setup(p)
				callErr := s.Call(func(c Context, _ *ownership.Window) error {
					return fn(c)
				})
				if tc.expectPanic {
					require.Error(t, callErr)
					require.Contains(t, callErr.Error(), secretMark+"-panic")
				} else {
					require.NoError(t, callErr)
				}

				stopErr := stop()
				report := m.DrainReport()
				require.True(t, report.Complete)
				require.Zero(t, report.Pending)
				require.Zero(t, m.workers.SimilarCount())

				if tc.expectRetire {
					require.Error(t, stopErr)
					require.Error(t, report.First)
					if wantErr != nil {
						require.ErrorIs(t, stopErr, wantErr)
						require.ErrorIs(t, report.First, wantErr)
					}
				} else {
					require.NoError(t, stopErr)
					require.NoError(t, report.First)
				}

				require.False(t, capLog.sawRequestIdent)
				raw := capLog.raw()
				for _, forbidden := range []string{uidStr, referer, secretMark, "goroutine", "worker_log_test.go"} {
					require.NotContains(t, raw, forbidden)
				}

				recs := capLog.records(t)
				require.Len(t, recs, 1)
				assertSanitizedLogRecord(t, recs[0], "WARN", "player stopped", tc.wantKind)
			})
		})
	}
}

func TestWorkerCaptureOmitsRecordTimeButRejectsTimeBusinessAttr(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 30, 2, 17, 18, 991_122_000, time.UTC)

	// Unmodified JSON handler serializes Record.Time containing 991122 (old false positive).
	var rawBuf bytes.Buffer
	rawRec := slog.NewRecord(ts, slog.LevelWarn, "player stopped", 0)
	rawRec.AddAttrs(slog.String("kind", sli.ErrorOther))
	require.NoError(t, slog.NewJSONHandler(&rawBuf, nil).Handle(t.Context(), rawRec))
	require.Contains(t, rawBuf.String(), "991122")

	// Cloned-and-zeroed handler omits automatic Record.Time and passes allowlist.
	logger, capLog := newLogCapture()
	cleanRec := slog.NewRecord(ts, slog.LevelWarn, "player stopped", 0)
	cleanRec.AddAttrs(slog.String("kind", sli.ErrorOther))
	require.NoError(t, logger.Handler().Handle(t.Context(), cleanRec))
	require.NotContains(t, capLog.raw(), "991122")
	require.NotContains(t, capLog.raw(), `"time"`)
	recs := capLog.records(t)
	require.Len(t, recs, 1)
	assertSanitizedLogRecord(t, recs[0], "WARN", "player stopped", sli.ErrorOther)

	// Explicit business attribute time=991122 remains visible and is rejected by allowlist.
	leakLogger, leakCap := newLogCapture()
	leakRec := slog.NewRecord(ts, slog.LevelWarn, "player stopped", 0)
	leakRec.AddAttrs(slog.String("kind", sli.ErrorOther), slog.String("time", "991122"))
	require.NoError(t, leakLogger.Handler().Handle(t.Context(), leakRec))
	require.Contains(t, leakCap.raw(), `"time":"991122"`)
	leakRecs := leakCap.records(t)
	require.Len(t, leakRecs, 1)
	require.Equal(t, "991122", leakRecs[0]["time"])
	allowed := map[string]struct{}{"level": {}, "msg": {}, "kind": {}}
	_, ok := allowed["time"]
	require.False(t, ok)
}
