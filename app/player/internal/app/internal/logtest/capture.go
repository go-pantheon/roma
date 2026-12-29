package logtest

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/stretchr/testify/require"
)

type ctxKey struct{}

// WithIdentityMarker attaches a synthetic identity marker to ctx so Capture
// can detect when a request context leaks into slog handlers.
func WithIdentityMarker(ctx context.Context, marker string) context.Context {
	return context.WithValue(ctx, ctxKey{}, marker)
}

// AllowedKinds returns the finite bounded error classes from pkg/sli.
func AllowedKinds() []string {
	return []string{
		sli.ErrorInternal,
		sli.ErrorTimeout,
		sli.ErrorUnavailable,
		sli.ErrorInvalid,
		sli.ErrorUnauthorized,
		sli.ErrorOther,
	}
}

type Record struct {
	Level   slog.Level
	Message string
	Attrs   map[string]slog.Value
	Dups    []string
	CtxLeak bool
}

type Capture struct {
	mu      sync.Mutex
	records []Record
	buf     bytes.Buffer
}

func NewCapture() *Capture {
	return &Capture{}
}

func (c *Capture) Logger() *slog.Logger {
	jsonHandler := slog.NewJSONHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(&captureHandler{capture: c, next: jsonHandler})
}

func (c *Capture) Snapshot() ([]Record, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.records), c.buf.String()
}

// AssertSummary checks one captured record against the exact level, fixed
// message, attribute whitelist (optional module + required bounded kind), and
// verifies no request context leaked into the slog handler.
func AssertSummary(t *testing.T, rec Record, raw string, wantLevel slog.Level, wantMsg, wantModule, wantKind string) {
	t.Helper()
	require.Equal(t, wantLevel, rec.Level, "raw logs:\n%s", raw)
	require.Equal(t, wantMsg, rec.Message, "raw logs:\n%s", raw)
	require.False(t, rec.CtxLeak, "request context leaked to slog handler:\n%s", raw)
	require.Empty(t, rec.Dups, "duplicate attrs in log:\n%s", raw)

	wantCount := 1
	if wantModule != "" {
		wantCount = 2
	}
	require.Len(t, rec.Attrs, wantCount, "unexpected attrs=%v raw:\n%s", rec.Attrs, raw)
	if wantModule != "" {
		require.Equal(t, wantModule, rec.Attrs["module"].String(), "raw logs:\n%s", raw)
	}
	gotKind := rec.Attrs["kind"].String()
	require.Contains(t, AllowedKinds(), gotKind, "raw logs:\n%s", raw)
	if wantKind != "" {
		require.Equal(t, wantKind, gotKind, "raw logs:\n%s", raw)
	}
}

// AssertNoForbidden checks that none of the forbidden tokens appear in raw logs.
func AssertNoForbidden(t *testing.T, raw string, forbidden ...string) {
	t.Helper()
	for _, token := range forbidden {
		require.NotContains(t, raw, token, "raw logs:\n%s", raw)
	}
}

type captureHandler struct {
	capture *Capture
	next    slog.Handler
	prefix  []slog.Attr
}

func (h *captureHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *captureHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value)
	var dups []string
	recordAttr := func(a slog.Attr) bool {
		if a.Equal(slog.Attr{}) {
			return true
		}
		if _, exists := attrs[a.Key]; exists {
			dups = append(dups, a.Key)
		}
		attrs[a.Key] = a.Value.Resolve()
		return true
	}
	for _, a := range h.prefix {
		recordAttr(a)
	}
	r.Attrs(recordAttr)

	clean := r.Clone()
	clean.Time = time.Time{}

	ctxLeak := false
	if ctx != nil {
		if v, ok := ctx.Value(ctxKey{}).(string); ok && v != "" {
			ctxLeak = true
			clean.AddAttrs(slog.String("leaked_ctx", v))
		}
		if _, ok := ctx.(interface{ UID() int64 }); ok {
			ctxLeak = true
		}
	}

	h.capture.mu.Lock()
	h.capture.records = append(h.capture.records, Record{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
		Dups:    dups,
		CtxLeak: ctxLeak,
	})
	err := h.next.Handle(ctx, clean)
	h.capture.mu.Unlock()
	return err
}

func (h *captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.prefix)+len(attrs))
	merged = append(merged, h.prefix...)
	merged = append(merged, attrs...)
	return &captureHandler{
		capture: h.capture,
		next:    h.next.WithAttrs(attrs),
		prefix:  merged,
	}
}

func (h *captureHandler) WithGroup(name string) slog.Handler {
	return &captureHandler{
		capture: h.capture,
		next:    h.next.WithGroup(name),
		prefix:  h.prefix,
	}
}
