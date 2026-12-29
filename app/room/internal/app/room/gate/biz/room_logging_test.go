package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type bizSyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *bizSyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *bizSyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type failingReleaseRepo struct {
	releaseErr error
}

func (failingReleaseRepo) BootID() string                              { return "biz-log-node" }
func (failingReleaseRepo) Valid(t ownership.Token) bool                { return t.BootID == "biz-log-node" }
func (failingReleaseRepo) Retire()                                     {}
func (failingReleaseRepo) Alive(context.Context, string) (bool, error) { return true, nil }
func (failingReleaseRepo) Acquire(_ context.Context, id int64, _ bool) (ownership.Token, space.State, error) {
	return ownership.Token{Epoch: 1, BootID: "biz-log-node", ActivationID: strconv.FormatInt(id, 10)}, space.New(id, 1, 778899, 100), nil
}
func (r failingReleaseRepo) Release(context.Context, int64, ownership.Token, int64) error {
	return r.releaseErr
}
func (failingReleaseRepo) Save(context.Context, ownership.Token, space.State) error { return nil }
func (failingReleaseRepo) Project(context.Context, ownership.Token, space.State)    {}
func (failingReleaseRepo) List(context.Context, int64, int64) ([]space.State, error) {
	return nil, nil
}

type bizTestNode struct{}

func (bizTestNode) BootID() string                              { return "biz-log-node" }
func (bizTestNode) Valid() bool                                 { return true }
func (bizTestNode) Retire()                                     {}
func (bizTestNode) Alive(context.Context, string) (bool, error) { return true, nil }

func parseBizJSONLogs(t *testing.T, raw string) []map[string]any {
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

func assertBizFailureRecord(t *testing.T, rec map[string]any, wantMsg, wantKind string) {
	t.Helper()
	allowed := map[string]struct{}{
		"level": {}, "msg": {}, "kind": {},
	}
	for k := range rec {
		_, ok := allowed[k]
		require.True(t, ok, "unexpected attribute %q in log record %v", k, rec)
	}
	require.Equal(t, "ERROR", rec["level"])
	require.Equal(t, wantMsg, rec["msg"])
	require.Equal(t, wantKind, rec["kind"])
}

type bizCtxInspectHandler struct {
	next slog.Handler
}

func (h *bizCtxInspectHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *bizCtxInspectHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := r.Clone()
	clean.Time = time.Time{}
	if uid := xcontext.UIDOrZero(ctx); uid != 0 {
		clean.AddAttrs(slog.Int64("leaked_uid", uid))
	}
	if oid := xcontext.OIDOrZero(ctx); oid != 0 {
		clean.AddAttrs(slog.Int64("leaked_oid", oid))
	}
	return h.next.Handle(ctx, clean)
}

func (h *bizCtxInspectHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &bizCtxInspectHandler{next: h.next.WithAttrs(attrs)}
}

func (h *bizCtxInspectHandler) WithGroup(name string) slog.Handler {
	return &bizCtxInspectHandler{next: h.next.WithGroup(name)}
}

func TestRoomUseCaseActivationAndDrainLogsSanitized(t *testing.T) { //nolint:paralleltest // mutates global slog.Default
	cases := []struct {
		name      string
		err       error
		wantKind  string
		checkErr  func(t *testing.T, err error)
		forbidden []string
	}{
		{
			name:     "timeout release error",
			err:      fmt.Errorf("secret-drain-detail room=991122 owner=778899: %w", context.DeadlineExceeded),
			wantKind: sli.ErrorTimeout,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, context.DeadlineExceeded)
			},
			forbidden: []string{"991122", "778899", "secret-drain-detail"},
		},
		{
			name:     "unavailable release error",
			err:      status.Error(codes.Unavailable, "secret-mongo-uri room=991122"),
			wantKind: sli.ErrorUnavailable,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				require.Equal(t, codes.Unavailable, status.Code(err))
			},
			forbidden: []string{"991122", "secret-mongo-uri"},
		},
		{
			name:     "unknown ownership release error",
			err:      fmt.Errorf("secret-unknown-release room=991122: %w", ownership.ErrUnknown),
			wantKind: sli.ErrorOther,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, ownership.ErrUnknown)
			},
			forbidden: []string{"991122", "secret-unknown-release"},
		},
		{
			name:     "plain error",
			err:      errors.New("secret-plain-err room=991122"),
			wantKind: sli.ErrorOther,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				require.Error(t, err)
			},
			forbidden: []string{"991122", "secret-plain-err"},
		},
	}

	for _, tc := range cases { //nolint:paralleltest // mutates global slog.Default
		t.Run(tc.name, func(t *testing.T) {
			buf := &bizSyncBuf{}
			prev := slog.Default()
			slog.SetDefault(slog.New(&bizCtxInspectHandler{
				next: slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}),
			}))
			t.Cleanup(func() { slog.SetDefault(prev) })

			uc, _ := NewRoomUseCase(failingReleaseRepo{releaseErr: tc.err}, bizTestNode{})
			ctx := xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), metadata.Pairs(
				xcontext.CtxUID, "778899",
				xcontext.CtxOID, "991122",
			)))

			b, err := uc.Bind(ctx, false, false)
			require.NoError(t, err)
			defer b.Close()

			drainErr := uc.DrainResult()
			tc.checkErr(t, drainErr)

			raw := buf.String()
			recs := parseBizJSONLogs(t, raw)
			require.Len(t, recs, 2, "expected activation stopped + drain incomplete records, got: %s", raw)
			assertBizFailureRecord(t, recs[0], "room activation stopped", tc.wantKind)
			assertBizFailureRecord(t, recs[1], "room drain incomplete", tc.wantKind)

			for _, secret := range tc.forbidden {
				require.NotContains(t, raw, secret, "log output leaked forbidden marker %q", secret)
			}
		})
	}
}

func TestBizCaptureOmitsRecordTimeButRejectsTimeBusinessAttr(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 30, 2, 17, 18, 991_122_000, time.UTC)

	// Unmodified JSON handler serializes Record.Time containing 991122 (old false positive).
	rawBuf := &bizSyncBuf{}
	rawRec := slog.NewRecord(ts, slog.LevelError, "room drain incomplete", 0)
	rawRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, slog.NewJSONHandler(rawBuf, nil).Handle(t.Context(), rawRec))
	require.Contains(t, rawBuf.String(), "991122")

	// Cloned-and-zeroed handler omits automatic Record.Time and passes allowlist.
	cleanBuf := &bizSyncBuf{}
	h := &bizCtxInspectHandler{next: slog.NewJSONHandler(cleanBuf, nil)}
	cleanRec := slog.NewRecord(ts, slog.LevelError, "room drain incomplete", 0)
	cleanRec.AddAttrs(slog.String("kind", sli.ErrorTimeout))
	require.NoError(t, h.Handle(t.Context(), cleanRec))
	require.NotContains(t, cleanBuf.String(), "991122")
	require.NotContains(t, cleanBuf.String(), `"time"`)
	recs := parseBizJSONLogs(t, cleanBuf.String())
	require.Len(t, recs, 1)
	assertBizFailureRecord(t, recs[0], "room drain incomplete", sli.ErrorTimeout)

	// Explicit business attribute time=991122 remains visible and is not in allowlist.
	leakBuf := &bizSyncBuf{}
	leakH := &bizCtxInspectHandler{next: slog.NewJSONHandler(leakBuf, nil)}
	leakRec := slog.NewRecord(ts, slog.LevelError, "room drain incomplete", 0)
	leakRec.AddAttrs(slog.String("kind", sli.ErrorTimeout), slog.String("time", "991122"))
	require.NoError(t, leakH.Handle(t.Context(), leakRec))
	require.Contains(t, leakBuf.String(), `"time":"991122"`)
	leakRecs := parseBizJSONLogs(t, leakBuf.String())
	require.Len(t, leakRecs, 1)
	require.Equal(t, "991122", leakRecs[0]["time"])
	allowed := map[string]struct{}{"level": {}, "msg": {}, "kind": {}}
	_, ok := allowed["time"]
	require.False(t, ok)
}
