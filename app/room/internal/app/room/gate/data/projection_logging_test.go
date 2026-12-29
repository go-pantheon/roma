package data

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
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type projectionCtxKey struct{}

type projectionCtxInspectHandler struct {
	next slog.Handler
}

func (h *projectionCtxInspectHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *projectionCtxInspectHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := r.Clone()
	clean.Time = time.Time{}
	if v, ok := ctx.Value(projectionCtxKey{}).(string); ok && v != "" {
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

func (h *projectionCtxInspectHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &projectionCtxInspectHandler{next: h.next.WithAttrs(attrs)}
}

func (h *projectionCtxInspectHandler) WithGroup(name string) slog.Handler {
	return &projectionCtxInspectHandler{next: h.next.WithGroup(name)}
}

type projectionSyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *projectionSyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *projectionSyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubProjectionIndex struct {
	redis.UniversalClient
	addErr error
	remErr error
}

func (s *stubProjectionIndex) ZAddNX(_ context.Context, _ string, _ ...redis.Z) *redis.IntCmd {
	return redis.NewIntResult(0, s.addErr)
}

func (s *stubProjectionIndex) ZRem(_ context.Context, _ string, _ ...any) *redis.IntCmd {
	return redis.NewIntResult(0, s.remErr)
}

func parseProjectionJSONLogs(t *testing.T, raw string) []map[string]any {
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

func TestRoomProjectionFailureLogsSanitized(t *testing.T) { //nolint:paralleltest // mutates global slog.Default
	const (
		uidStr = "778899"
		oidNum = int64(991122)
		oidStr = "991122"
	)

	makeCtx := func(t *testing.T) context.Context {
		t.Helper()
		ctx := xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			xcontext.CtxUID, uidStr,
			xcontext.CtxOID, oidStr,
		)))
		return context.WithValue(ctx, projectionCtxKey{}, "ctx-secret-projection-marker")
	}

	cases := []struct {
		name      string
		closed    bool
		err       error
		wantKind  string
		forbidden []string
	}{
		{
			name:     "open room ZAddNX timeout",
			closed:   false,
			err:      fmt.Errorf("redis 10.0.0.9:6379 key=pantheon:rooms:secret-db room=991122: %w", context.DeadlineExceeded),
			wantKind: sli.ErrorTimeout,
			forbidden: []string{
				uidStr, oidStr, "ctx-secret-projection-marker", "10.0.0.9", "secret-db",
				"leaked_ctx", "leaked_uid", "leaked_oid",
			},
		},
		{
			name:     "closed room ZRem unavailable",
			closed:   true,
			err:      status.Error(codes.Unavailable, "redis-auth-secret room=991122"),
			wantKind: sli.ErrorUnavailable,
			forbidden: []string{
				uidStr, oidStr, "ctx-secret-projection-marker", "redis-auth-secret",
				"leaked_ctx", "leaked_uid", "leaked_oid",
			},
		},
		{
			name:     "open room ZAddNX plain error",
			closed:   false,
			err:      errors.New("WRONGTYPE secret-payload room=991122"),
			wantKind: sli.ErrorOther,
			forbidden: []string{
				uidStr, oidStr, "ctx-secret-projection-marker", "WRONGTYPE", "secret-payload",
				"leaked_ctx", "leaked_uid", "leaked_oid",
			},
		},
	}

	for _, tc := range cases { //nolint:paralleltest // mutates global slog.Default
		t.Run(tc.name, func(t *testing.T) {
			buf := &projectionSyncBuf{}
			prev := slog.Default()
			slog.SetDefault(slog.New(&projectionCtxInspectHandler{
				next: slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}),
			}))
			t.Cleanup(func() { slog.SetDefault(prev) })

			idx := &stubProjectionIndex{}
			if tc.closed {
				idx.remErr = tc.err
			} else {
				idx.addErr = tc.err
			}
			repo := &roomMongoRepo{
				index: idx,
				key:   "pantheon:rooms:secret-db",
			}

			repo.projectIndex(makeCtx(t), space.State{
				ID:      oidNum,
				Version: 2,
				Closed:  tc.closed,
			})

			raw := buf.String()
			recs := parseProjectionJSONLogs(t, raw)
			require.Len(t, recs, 1, "expected 1 projection pending log record, got: %s", raw)
			rec := recs[0]
			allowed := map[string]struct{}{
				"level": {}, "msg": {}, "kind": {},
			}
			for k := range rec {
				_, ok := allowed[k]
				require.True(t, ok, "unexpected attribute %q in log record %v", k, rec)
			}
			require.Equal(t, "ERROR", rec["level"])
			require.Equal(t, "room projection pending", rec["msg"])
			require.Equal(t, tc.wantKind, rec["kind"])
			for _, secret := range tc.forbidden {
				require.NotContains(t, raw, secret, "log output leaked forbidden marker %q", secret)
			}
		})
	}

	t.Run("success and skipped projection emit no log", func(t *testing.T) {
		buf := &projectionSyncBuf{}
		prev := slog.Default()
		slog.SetDefault(slog.New(&projectionCtxInspectHandler{
			next: slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}),
		}))
		t.Cleanup(func() { slog.SetDefault(prev) })

		repo := &roomMongoRepo{
			index: &stubProjectionIndex{},
			key:   "pantheon:rooms:ok",
		}
		repo.projectIndex(makeCtx(t), space.State{ID: oidNum, Version: 1})
		repo.Project(makeCtx(t), ownership.Token{BootID: "any"}, space.State{ID: oidNum, Version: 0})
		require.Empty(t, strings.TrimSpace(buf.String()))
	})
}

func TestProjectionCaptureOmitsRecordTimeButRejectsTimeBusinessAttr(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 30, 2, 17, 18, 991_122_000, time.UTC)

	// Unmodified JSON handler serializes Record.Time containing 991122 (old false positive).
	rawBuf := &projectionSyncBuf{}
	rawRec := slog.NewRecord(ts, slog.LevelError, "room projection pending", 0)
	rawRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, slog.NewJSONHandler(rawBuf, nil).Handle(t.Context(), rawRec))
	require.Contains(t, rawBuf.String(), "991122")

	// Cloned-and-zeroed handler omits automatic Record.Time and passes allowlist.
	cleanBuf := &projectionSyncBuf{}
	h := &projectionCtxInspectHandler{next: slog.NewJSONHandler(cleanBuf, nil)}
	cleanRec := slog.NewRecord(ts, slog.LevelError, "room projection pending", 0)
	cleanRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, h.Handle(t.Context(), cleanRec))
	require.NotContains(t, cleanBuf.String(), "991122")
	require.NotContains(t, cleanBuf.String(), `"time"`)
	recs := parseProjectionJSONLogs(t, cleanBuf.String())
	require.Len(t, recs, 1)
	allowed := map[string]struct{}{"level": {}, "msg": {}, "kind": {}}
	for k := range recs[0] {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected attribute %q", k)
	}
	require.Equal(t, "ERROR", recs[0]["level"])
	require.Equal(t, "room projection pending", recs[0]["msg"])
	require.Equal(t, sli.ErrorTimeout, recs[0]["kind"])

	// Explicit business attribute time=991122 remains visible and is rejected by allowlist.
	leakBuf := &projectionSyncBuf{}
	leakH := &projectionCtxInspectHandler{next: slog.NewJSONHandler(leakBuf, nil)}
	leakRec := slog.NewRecord(ts, slog.LevelError, "room projection pending", 0)
	leakRec.AddAttrs(slog.String("kind", sli.ErrorTimeout), slog.String("time", "991122"))
	require.NoError(t, leakH.Handle(t.Context(), leakRec))
	require.Contains(t, leakBuf.String(), `"time":"991122"`)
	leakRecs := parseProjectionJSONLogs(t, leakBuf.String())
	require.Len(t, leakRecs, 1)
	require.Equal(t, "991122", leakRecs[0]["time"])
	_, ok := allowed["time"]
	require.False(t, ok)
}
