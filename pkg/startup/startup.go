// Package startup provides one-shot snapshot configuration loading, startup log
// silencing/gating/restoration, panic recovery, safe third-party client logging,
// and sanitized stage error reporting for formal Roma service entrypoints.
package startup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/redis/go-redis/v9"
)

const (
	StageArguments      = "arguments"
	StageMode           = "mode"
	StageConfigPath     = "config_path"
	StageConfigLoad     = "config_load"
	StageConfigScan     = "config_scan"
	StageConfigClose    = "config_close"
	StageConfigRequired = "config_required"
	StageSchemaInit     = "schema_init"
	StageSchemaVerify   = "schema_verify"
	StageDependencyInit = "dependency_init"
	StageCatalogLoad    = "catalog_load"
	StageLifecycle      = "lifecycle"
	StageStartupPanic   = "startup_panic"
)

var (
	errRecoveredPanic = errors.New("startup panic recovered")
	runtimeGate       atomic.Pointer[Gate]
	redisLoggerOnce   sync.Once
)

// Error classifies a startup or lifecycle failure into a fixed public stage
// without exposing underlying configuration values, paths, or driver errors in
// Error().
type Error struct {
	Stage string
	Err   error
}

// Error returns a sanitized stage message without underlying error text.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return "startup failed stage=" + e.Stage
}

// Unwrap returns the underlying error for internal programmatic inspection.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Fail attaches a fixed startup stage to err.
func Fail(stage string, err error) error {
	if err == nil {
		err = errors.New(stage)
	}
	return &Error{Stage: stage, Err: err}
}

// StageOf extracts the startup stage from err if present.
func StageOf(err error) (string, bool) {
	var target *Error
	if errors.As(err, &target) && target != nil && target.Stage != "" {
		return target.Stage, true
	}
	return "", false
}

// ExitCode returns 0 for nil, 2 for argument errors, and 1 for other failures.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if stage, ok := StageOf(err); ok && stage == StageArguments {
		return 2
	}
	return 1
}

// FormatFailure returns the fixed single-line diagnostic string for a service
// startup failure.
func FormatFailure(service, stage string) string {
	if stage == "" {
		stage = StageDependencyInit
	}
	return service + " startup failed stage=" + stage
}

// WriteFailure writes a fixed single-line sanitized diagnostic message to w
// (defaulting to os.Stderr when w is nil).
func WriteFailure(w io.Writer, service, stage string) {
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintln(w, FormatFailure(service, stage))
}

// WriteUsage writes static usage text and registered flag defaults to w
// (defaulting to os.Stderr when w is nil), then restores fs output to discard.
func WriteUsage(w io.Writer, header string, fs *flag.FlagSet) {
	if w == nil {
		w = os.Stderr
	}
	if header != "" {
		_, _ = fmt.Fprintln(w, header)
	}
	if fs != nil {
		fs.SetOutput(w)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
}

// Recover converts an unexpected panic into a sanitized startup_panic error.
// Call it via defer startup.Recover(&err).
func Recover(errp *error) {
	if r := recover(); r != nil && errp != nil {
		*errp = Fail(StageStartupPanic, errRecoveredPanic)
	}
}

// LogState captures default slog and stdlib log settings for later restoration.
type LogState struct {
	logger *slog.Logger
	out    io.Writer
	flags  int
	valid  bool
}

// SilenceLogs discards both default slog and stdlib log output and returns the
// previous state for restoration.
func SilenceLogs() LogState {
	state := LogState{
		logger: slog.Default(),
		out:    log.Writer(),
		flags:  log.Flags(),
		valid:  true,
	}

	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)

	return state
}

// Restore restores the previously captured default slog and stdlib log state.
func (s LogState) Restore() {
	if !s.valid {
		return
	}
	slog.SetDefault(s.logger)
	log.SetFlags(s.flags)
	log.SetOutput(s.out)
}

// Gate suppresses wrapped slog handlers and io.Writers until Open is called.
type Gate struct {
	open atomic.Bool
}

// NewGate creates a closed log gate.
func NewGate() *Gate {
	return &Gate{}
}

// Open enables output on all loggers and writers wrapped by this gate.
func (g *Gate) Open() {
	if g != nil {
		g.open.Store(true)
	}
}

// IsOpen reports whether the gate currently allows output.
func (g *Gate) IsOpen() bool {
	return g == nil || g.open.Load()
}

// Wrap returns a logger whose handler suppresses all records (including derived
// WithAttrs/WithGroup loggers) until the gate is opened.
func (g *Gate) Wrap(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return slog.New(gateHandler{next: logger.Handler(), gate: g})
}

// Writer returns an io.Writer that discards bytes until the gate is opened.
func (g *Gate) Writer(dst io.Writer) io.Writer {
	if dst == nil {
		dst = io.Discard
	}
	return gateWriter{dst: dst, gate: g}
}

type gateHandler struct {
	next slog.Handler
	gate *Gate
}

func (h gateHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.gate.IsOpen() && h.next.Enabled(ctx, level)
}

func (h gateHandler) Handle(ctx context.Context, r slog.Record) error {
	if !h.gate.IsOpen() {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h gateHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return gateHandler{next: h.next.WithAttrs(attrs), gate: h.gate}
}

func (h gateHandler) WithGroup(name string) slog.Handler {
	return gateHandler{next: h.next.WithGroup(name), gate: h.gate}
}

type gateWriter struct {
	dst  io.Writer
	gate *Gate
}

func (w gateWriter) Write(p []byte) (int, error) {
	if !w.gate.IsOpen() {
		return len(p), nil
	}
	return w.dst.Write(p)
}

// InstallGatedLogger constructs the service logger via initFn, wraps it behind
// a closed Gate, installs the gated logger as slog.Default(), routes stdlib log
// through the same Gate, and arms OpenRuntimeLogs() to open it only after
// registration and AfterStart succeed. Call disarm via defer after cleanup so
// failed startup cleanups remain completely silent.
func InstallGatedLogger(initFn func() *slog.Logger, state LogState) (gatedLogger *slog.Logger, disarm func()) {
	raw := initFn()
	g := NewGate()
	gatedLogger = g.Wrap(raw)

	// Immediately replace slog.Default() installed by initFn (e.g. xlog.Init)
	// with the closed gated logger and keep stdlib log behind the same gate.
	slog.SetDefault(gatedLogger)
	if state.valid {
		log.SetFlags(state.flags)
		log.SetOutput(g.Writer(state.out))
	} else {
		log.SetOutput(g.Writer(io.Discard))
	}

	prev := runtimeGate.Swap(g)
	var once sync.Once
	disarm = func() {
		once.Do(func() {
			runtimeGate.CompareAndSwap(g, prev)
		})
	}
	return gatedLogger, disarm
}

// OpenRuntimeLogs opens the currently armed process-level runtime log gate.
// Safe to call concurrently and a no-op when no gate is armed.
func OpenRuntimeLogs() {
	if g := runtimeGate.Load(); g != nil {
		g.Open()
	}
}

type observedRegistrar struct {
	registry.Registrar
	registered *atomic.Bool
}

func (r *observedRegistrar) Register(ctx context.Context, service *registry.ServiceInstance) error {
	if err := r.Registrar.Register(ctx, service); err != nil {
		return err
	}
	r.registered.Store(true)
	return nil
}

// ObserveRegistrar wraps inner so callers can verify that the inner registrar's
// Register call actually succeeded (returned nil), independent of Lifecycle
// wrappers that record errors and return nil to Kratos.
func ObserveRegistrar(inner registry.Registrar) (registry.Registrar, func() bool) {
	if inner == nil {
		return nil, func() bool { return false }
	}
	var registered atomic.Bool
	return &observedRegistrar{Registrar: inner, registered: &registered}, registered.Load
}

type safeRedisLogger struct{}

func (safeRedisLogger) Printf(ctx context.Context, _ string, _ ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Never format raw go-redis messages or arguments (which may contain host/port
	// sentinels, credentials, or raw dial errors). Routing a fixed summary through
	// slog.Default() ensures startup failures remain silent while steady-state
	// runtime notices remain observable once the runtime log gate opens.
	slog.WarnContext(ctx, "redis client notice")
}

// InstallSafeRedisLogger replaces go-redis's process-wide stderr logger exactly
// once with a sanitized logger that never prints raw addresses or dial errors.
// Must be called before constructing any Redis client.
func InstallSafeRedisLogger() {
	redisLoggerOnce.Do(func() {
		redis.SetLogger(safeRedisLogger{})
	})
}

type noopWatcher struct{}

func (*noopWatcher) Next() ([]*config.KeyValue, error) {
	return nil, context.Canceled
}

func (*noopWatcher) Stop() error {
	return nil
}

type snapshotSource struct {
	src config.Source
}

// SnapshotSource wraps a Kratos config.Source for one-shot startup loading.
// Watch returns an empty watcher holding no source reference whose Next
// immediately returns context.Canceled and whose Stop has no side effects.
func SnapshotSource(src config.Source) config.Source {
	return snapshotSource{src: src}
}

func (s snapshotSource) Load() ([]*config.KeyValue, error) {
	if s.src == nil {
		return nil, errors.New("nil config source")
	}
	return s.src.Load()
}

func (snapshotSource) Watch() (config.Watcher, error) {
	return &noopWatcher{}, nil
}

// LoadSnapshot loads, scans, and closes Kratos config sources as a one-shot
// snapshot without starting real background watchers, while silencing both
// default slog and stdlib log and restoring them before returning.
func LoadSnapshot(sources []config.Source, targets ...any) error {
	wrapped := make([]config.Source, 0, len(sources))
	for _, src := range sources {
		wrapped = append(wrapped, SnapshotSource(src))
	}
	c := config.New(config.WithSource(wrapped...))
	return loadSnapshotConfig(c, targets...)
}

func loadSnapshotConfig(c config.Config, targets ...any) error {
	state := SilenceLogs()
	defer state.Restore()

	if err := c.Load(); err != nil {
		_ = c.Close()
		return Fail(StageConfigLoad, err)
	}
	for _, target := range targets {
		if target == nil {
			continue
		}
		if err := c.Scan(target); err != nil {
			_ = c.Close()
			return Fail(StageConfigScan, err)
		}
	}
	if err := c.Close(); err != nil {
		return Fail(StageConfigClose, err)
	}
	return nil
}
