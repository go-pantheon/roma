package startup

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type spySource struct {
	kvs         []*config.KeyValue
	loadErr     error
	watchCalled atomic.Bool
}

func (s *spySource) Load() ([]*config.KeyValue, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.kvs, nil
}

func (s *spySource) Watch() (config.Watcher, error) {
	s.watchCalled.Store(true)
	return nil, errors.New("underlying Watch must never be called")
}

type closeFailConfig struct {
	closeErr error
}

func (*closeFailConfig) Load() error                         { return nil }
func (*closeFailConfig) Scan(any) error                      { return nil }
func (*closeFailConfig) Value(string) config.Value           { return nil }
func (*closeFailConfig) Watch(string, config.Observer) error { return nil }
func (c *closeFailConfig) Close() error                      { return c.closeErr }

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSnapshotSourceNeverStartsUnderlyingWatch(t *testing.T) {
	t.Parallel()

	spy := &spySource{
		kvs: []*config.KeyValue{{Key: "k", Value: []byte("v")}},
	}
	wrapped := SnapshotSource(spy)

	kvs, err := wrapped.Load()
	require.NoError(t, err)
	require.Len(t, kvs, 1)

	w, err := wrapped.Watch()
	require.NoError(t, err)
	require.False(t, spy.watchCalled.Load())

	_, err = w.Next()
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, w.Stop())
	require.False(t, spy.watchCalled.Load())
}

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestLoadSnapshotPreservesEnvToFileOrderAndRestoresLogs(t *testing.T) {
	t.Setenv("R57TEST_COLOR", "env-color")
	t.Setenv("R57TEST_NODE", "env-node")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("COLOR: file-color\ncolor: \"${COLOR:default}\"\nnode: \"${NODE:default}\"\n"), 0o600))

	var slogBuf, stdBuf syncedBuffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(log.Lshortfile)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	var target struct {
		Color string `json:"color"`
		Node  string `json:"node"`
	}
	err := LoadSnapshot([]config.Source{env.NewSource("R57TEST_"), file.NewSource(path)}, &target)
	require.NoError(t, err)
	require.Equal(t, "file-color", target.Color)
	require.Equal(t, "env-node", target.Node)

	// Both slog and stdlib log must be restored intact for steady-state runtime logs.
	require.Equal(t, log.Lshortfile, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("runtime-slog-ok")
	log.Print("runtime-std-ok")
	require.Contains(t, slogBuf.String(), "runtime-slog-ok")
	require.Contains(t, stdBuf.String(), "runtime-std-ok")
}

//nolint:paralleltest // mutates default slog and stdlib log.
func TestLoadSnapshotSilencesSecretsOnLoadAndScanFailure(t *testing.T) {
	const (
		loadSentinel = "R57-UNIT-LOAD-SECRET"
		scanSentinel = "R57-UNIT-SCAN-SECRET"
	)

	var slogBuf, stdBuf syncedBuffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(0)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	badYAMLDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badYAMLDir, "config.yaml"),
		[]byte("secret: "+loadSentinel+"\nbroken: [\n"), 0o600))

	var dst struct {
		Data struct {
			Addr string `json:"addr"`
		} `json:"data"`
	}
	err := LoadSnapshot([]config.Source{file.NewSource(badYAMLDir)}, &dst)
	require.Error(t, err)
	stage, ok := StageOf(err)
	require.True(t, ok)
	require.Equal(t, StageConfigLoad, stage)
	require.NotContains(t, err.Error(), loadSentinel)
	require.NotContains(t, slogBuf.String(), loadSentinel)
	require.NotContains(t, stdBuf.String(), loadSentinel)

	badTypeDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badTypeDir, "config.yaml"),
		[]byte("data: \""+scanSentinel+"\"\n"), 0o600))

	err = LoadSnapshot([]config.Source{file.NewSource(badTypeDir)}, &dst)
	require.Error(t, err)
	stage, ok = StageOf(err)
	require.True(t, ok)
	require.Equal(t, StageConfigScan, stage)
	require.NotContains(t, err.Error(), scanSentinel)
	require.NotContains(t, slogBuf.String(), scanSentinel)
	require.NotContains(t, stdBuf.String(), scanSentinel)
}

//nolint:paralleltest // mutates default slog and stdlib log.
func TestLoadSnapshotClassifiesCloseFailure(t *testing.T) {
	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(log.LUTC)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	err := loadSnapshotConfig(&closeFailConfig{closeErr: errors.New("secret-close-detail")})
	require.Error(t, err)
	stage, ok := StageOf(err)
	require.True(t, ok)
	require.Equal(t, StageConfigClose, stage)
	require.NotContains(t, err.Error(), "secret-close-detail")
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("after-close-fail-slog")
	log.Print("after-close-fail-std")
	require.Contains(t, slogBuf.String(), "after-close-fail-slog")
	require.Contains(t, stdBuf.String(), "after-close-fail-std")
}

//nolint:paralleltest // mutates default slog and stdlib log to verify restoration after panic recovery.
func TestRecoverRestoresLogsAndHidesSecrets(t *testing.T) {
	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(log.LUTC | log.Lshortfile)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	runSilencedPanic := func() (err error) {
		defer Recover(&err)
		state := SilenceLogs()
		defer state.Restore()
		slog.Error("silenced-before-panic", "dsn", "secret-panic-dsn")
		panic("postgresql://user:secret-panic-pass@127.0.0.1:5432/pantheon")
	}

	err := runSilencedPanic()
	require.Error(t, err)
	stage, ok := StageOf(err)
	require.True(t, ok)
	require.Equal(t, StageStartupPanic, stage)
	require.NotContains(t, err.Error(), "secret-panic-pass")
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())
	require.Equal(t, log.LUTC|log.Lshortfile, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("after-panic-slog")
	log.Print("after-panic-std")
	require.Contains(t, slogBuf.String(), "after-panic-slog")
	require.Contains(t, stdBuf.String(), "after-panic-std")
}

func TestRecoverAndWriteFailureHideSecrets(t *testing.T) {
	t.Parallel()

	runPanic := func() (err error) {
		defer Recover(&err)
		panic("postgresql://user:secret-panic-pass@127.0.0.1:5432/pantheon")
	}

	err := runPanic()
	require.Error(t, err)
	stage, ok := StageOf(err)
	require.True(t, ok)
	require.Equal(t, StageStartupPanic, stage)
	require.NotContains(t, err.Error(), "secret-panic-pass")

	var out bytes.Buffer
	WriteFailure(&out, "player", stage)
	require.Equal(t, "player startup failed stage=startup_panic\n", out.String())
	require.Equal(t, 1, ExitCode(err))
	require.Equal(t, 2, ExitCode(Fail(StageArguments, errors.New("bad flag"))))
	require.Equal(t, 0, ExitCode(nil))
}

//nolint:paralleltest // mutates default slog, stdlib log, and process runtime gate.
func TestGatedLoggerSilencesDirectAndDefaultLogsUntilOpen(t *testing.T) {
	const (
		attachedProfile = "R57-XLOG-PROFILE-MARKER"
		attachedNode    = "R57-XLOG-NODE-MARKER"
		cleanupMarker   = "R57-CLEANUP-DSN-MARKER"
	)

	var prevSlogBuf, runtimeSlogBuf, stdBuf syncedBuffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&prevSlogBuf, nil)))
	log.SetFlags(log.LUTC)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	// Simulate startup failure: gate never opens; direct logger, derived With/Group
	// loggers, slog.Default(), stdlib log, and rollback cleanup must all stay silent.
	failState := SilenceLogs()
	gatedFail, disarmFail := InstallGatedLogger(func() *slog.Logger {
		raw := slog.New(slog.NewJSONHandler(&runtimeSlogBuf, nil)).With(
			"profile", attachedProfile,
			"node", attachedNode,
		)
		slog.SetDefault(raw)
		return raw
	}, failState)
	gatedFail.Error("direct-init-failed", "err", cleanupMarker)
	gatedFail.With("module", "sub").WithGroup("grp").Warn("derived-init-failed", "err", cleanupMarker)
	slog.Error("cleanup failed", "error", errors.New(cleanupMarker))
	log.Print(cleanupMarker)
	disarmFail()
	failState.Restore()

	require.Empty(t, runtimeSlogBuf.String())
	require.NotContains(t, prevSlogBuf.String(), attachedProfile)
	require.NotContains(t, prevSlogBuf.String(), attachedNode)
	require.NotContains(t, prevSlogBuf.String(), cleanupMarker)
	require.Empty(t, stdBuf.String())

	// Simulate startup success: OpenRuntimeLogs opens direct, default, and stdlib logs.
	okState := SilenceLogs()
	gatedOK, disarmOK := InstallGatedLogger(func() *slog.Logger {
		raw := slog.New(slog.NewJSONHandler(&runtimeSlogBuf, nil)).With(
			"profile", "DEV",
			"node", "node-0",
		)
		slog.SetDefault(raw)
		return raw
	}, okState)
	defer okState.Restore()
	defer disarmOK()

	derived := gatedOK.With("module", "biz")
	derived.Info("before-open-dropped")
	require.Empty(t, runtimeSlogBuf.String())

	OpenRuntimeLogs()
	derived.Info("after-open-direct")
	slog.Info("after-open-default")
	log.Print("after-open-stdlib")
	require.Contains(t, runtimeSlogBuf.String(), "after-open-direct")
	require.Contains(t, runtimeSlogBuf.String(), "after-open-default")
	require.NotContains(t, runtimeSlogBuf.String(), "before-open-dropped")
	require.Contains(t, stdBuf.String(), "after-open-stdlib")
}

//nolint:paralleltest // installs process-wide go-redis logger and swaps slog.Default.
func TestInstallSafeRedisLoggerSuppressesRawBadAddress(t *testing.T) {
	const sentinel = "127.0.0.1:R57_REDIS_SENTINEL:6379"

	InstallSafeRedisLogger()

	var slogBuf syncedBuffer
	prevSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevSlog) })

	// While startup logs are silenced, go-redis dial failure emits nothing at all.
	state := SilenceLogs()
	rdb := redis.NewClient(&redis.Options{
		Addr:        sentinel,
		MaxRetries:  1,
		DialTimeout: 50 * 1e6,
	})
	err := rdb.Ping(t.Context()).Err()
	require.Error(t, err)
	require.NoError(t, rdb.Close())
	state.Restore()
	require.Empty(t, slogBuf.String())

	// Once normal runtime logs are active, safeRedisLogger emits only fixed summary
	// and never leaks the raw bad address or dial error.
	safeRedisLogger{}.Printf(t.Context(), "redis: connection pool: failed to dial %s", sentinel)
	require.Contains(t, slogBuf.String(), "redis client notice")
	require.NotContains(t, slogBuf.String(), "R57_REDIS_SENTINEL")
}

type fakeRegistrar struct {
	err error
}

func (f fakeRegistrar) Register(context.Context, *registry.ServiceInstance) error   { return f.err }
func (f fakeRegistrar) Deregister(context.Context, *registry.ServiceInstance) error { return nil }

func TestObserveRegistrarTracksInnerSuccessOnly(t *testing.T) {
	t.Parallel()

	nilRR, nilOK := ObserveRegistrar(nil)
	require.Nil(t, nilRR)
	require.False(t, nilOK())

	failRR, failOK := ObserveRegistrar(fakeRegistrar{err: errors.New("register failed")})
	require.False(t, failOK())
	require.Error(t, failRR.Register(t.Context(), &registry.ServiceInstance{}))
	require.False(t, failOK())

	okRR, okCheck := ObserveRegistrar(fakeRegistrar{})
	require.False(t, okCheck())
	require.NoError(t, okRR.Register(t.Context(), &registry.ServiceInstance{}))
	require.True(t, okCheck())
}
