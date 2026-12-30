package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestPlayerConfigLoadValidationAndLogRestoration(t *testing.T) {
	t.Setenv("PANTHEON_NODE", "player-0")
	t.Setenv("PANTHEON_MONGO_SOURCE", "pantheon:pw@127.0.0.1:27017/pantheon")
	t.Setenv("PANTHEON_MONGO_DATABASE", "pantheon")
	t.Setenv("PANTHEON_MONGO_DIAL_TIMEOUT", "5s")
	t.Setenv("PANTHEON_POSTGRES_SOURCE", "postgresql://pantheon:pw@127.0.0.1:5432/pantheon")
	t.Setenv("PANTHEON_POSTGRES_DATABASE", "pantheon")
	t.Setenv("PANTHEON_POSTGRES_DIAL_TIMEOUT", "5s")
	t.Setenv("PANTHEON_REDIS_ADDR", "127.0.0.1:6379")
	t.Setenv("PANTHEON_REDIS_DIAL_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_READ_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_WRITE_TIMEOUT", "2s")
	t.Setenv("PANTHEON_ETCD_ENDPOINT", "127.0.0.1:2379")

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

	absConf, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	var bc conf.Bootstrap
	var rc conf.Registry
	require.NoError(t, loadPlayerConfig(absConf, &bc, &rc))
	require.NoError(t, validatePlayerBootstrap(&bc, &rc, false))
	require.NoError(t, validatePlayerBootstrap(&bc, nil, true))
	require.Equal(t, "roma.player.service", bc.GetLabel().GetService())
	require.Equal(t, "127.0.0.1:6379", bc.GetData().GetRedis().GetAddr())

	// Normal logging must work after snapshot load.
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("player-normal-log")
	log.Print("player-std-log")
	require.Contains(t, slogBuf.String(), "player-normal-log")
	require.Contains(t, stdBuf.String(), "player-std-log")
}

//nolint:paralleltest // mutates process env.
func TestPlayerRequiredValidatedBeforeSchemaVerifyAndInit(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("{}\n"), 0o600))

	for _, mode := range []string{"verify", "init"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Setenv("PANTHEON_SCHEMA_MODE", mode)
			err := run([]string{"-conf", dir})
			require.Error(t, err)
			stage, ok := startup.StageOf(err)
			require.True(t, ok)
			require.Equal(t, startup.StageConfigRequired, stage)
		})
	}
}

//nolint:paralleltest // mutates process env.
func TestPlayerInitScansBootstrapOnlyWithoutRegistryDependency(t *testing.T) {
	dir := t.TempDir()
	// Invalid etcd type would fail c.Scan(&rc), but Player init mode only scans
	// Bootstrap and must remain independent of Registry.
	yaml := `data:
  postgresql:
    source: "postgresql://127.0.0.1:5432/pantheon"
    database: "pantheon"
  mongo:
    source: "127.0.0.1:27017/pantheon"
    database: "pantheon"
etcd: "not-a-registry-object"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600))

	var bc conf.Bootstrap
	require.NoError(t, loadPlayerConfig(dir, &bc))
	require.NoError(t, validatePlayerBootstrap(&bc, nil, true))

	var rc conf.Registry
	err := loadPlayerConfig(dir, &bc, &rc)
	require.Error(t, err)
	stage, ok := startup.StageOf(err)
	require.True(t, ok)
	require.Equal(t, startup.StageConfigScan, stage)
}

//nolint:paralleltest // mutates process env.
func TestPlayerMissingEtcdRejectedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	// Full bootstrap config except etcd is omitted; must fail with config_required
	// before schema.Verify attempts any DB connection.
	yaml := `label:
  service: "roma.player.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "player-0"
trace:
  endpoint: "otel:4318"
log:
  type: "json"
  level: "error"
server:
  health: "0.0.0.0:8000"
  http:
    addr: "127.0.0.1:8100"
  grpc:
    addr: "127.0.0.1:9100"
data:
  postgresql:
    source: "postgresql://127.0.0.1:1/pantheon"
    database: "pantheon"
  mongo:
    source: "127.0.0.1:1/pantheon"
    database: "pantheon"
  redis:
    addr: "127.0.0.1:1"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600))
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")

	err := run([]string{"-conf", dir})
	require.Error(t, err)
	stage, ok := startup.StageOf(err)
	require.True(t, ok)
	require.Equal(t, startup.StageConfigRequired, stage)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubRegistrar struct {
	registerErr error
	onRegister  func()
	registered  chan struct{}
	mu          sync.Mutex
	instance    *registry.ServiceInstance
}

func (r *stubRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	r.mu.Lock()
	r.instance = s
	r.mu.Unlock()
	if r.onRegister != nil {
		r.onRegister()
	}
	if r.registerErr != nil {
		return r.registerErr
	}
	if r.registered != nil {
		close(r.registered)
	}
	return nil
}

func (*stubRegistrar) Deregister(context.Context, *registry.ServiceInstance) error { return nil }

//nolint:paralleltest // mutates default slog, stdlib log, runtime gate, and gRPC endpoint.
func TestPlayerRuntimeLogGateRegisterFailureAndSuccess(t *testing.T) {
	const (
		profileSentinel = "R57-PLAYER-PROFILE-SENTINEL"
		nodeSentinel    = "R57-PLAYER-NODE-SENTINEL"
		cleanupSentinel = "R57-PLAYER-CLEANUP-SENTINEL"
	)

	runCase := func(t *testing.T, registerErr error, retireOnRegister bool) string {
		t.Helper()
		var logBuf lockedBuffer
		state := startup.SilenceLogs()
		defer state.Restore()
		gatedLogger, disarm := startup.InstallGatedLogger(func() *slog.Logger {
			raw := slog.New(slog.NewJSONHandler(&logBuf, nil)).With(
				"profile", profileSentinel,
				"node", nodeSentinel,
			)
			slog.SetDefault(raw)
			return raw
		}, state)
		defer disarm()

		node := new(shutdownNode)
		manager, cleanup := life.NewManager(gatedLogger, node, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) {
			return &shutdownPlayer{}, false, nil
		})
		defer func() { _ = cleanup() }()

		web := func() *http.Server {
			return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
		}
		rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
		reg := &stubRegistrar{registerErr: registerErr, registered: make(chan struct{})}
		if retireOnRegister {
			reg.onRegister = node.Retire
		}
		gate := admission.New(node)
		app, err := newApp(web(), rpc, &health.Server{Server: web()}, &conf.Label{
			Service: "roma.player.service",
			Profile: profileSentinel,
			Node:    nodeSentinel,
		}, reg, node, &core.Manager{Manager: manager}, gate, startup.ServerID(startup.DefaultServerID))
		require.NoError(t, err)

		if registerErr != nil {
			err = app.Run()
			require.Error(t, err)
			// Simulate failure cleanup logging while gate is still armed and closed.
			slog.Error("player cleanup failed", "error", cleanupSentinel)
			gatedLogger.Error("direct cleanup failed", "error", cleanupSentinel)
			return logBuf.String()
		}

		done := make(chan error, 1)
		go func() { done <- app.Run() }()
		select {
		case <-reg.registered:
		case err := <-done:
			t.Fatalf("app exited before registration: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("registration timed out")
		}
		if retireOnRegister {
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("retired shutdown timed out")
			}
			slog.Error("retired cleanup failed", "error", cleanupSentinel)
			gatedLogger.Error("direct retired cleanup failed", "error", cleanupSentinel)
			return logBuf.String()
		}
		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(logBuf.String()), []byte("service is running"))
		}, 5*time.Second, 5*time.Millisecond)
		gatedLogger.Info("player-steady-state-ok")
		require.NoError(t, app.Stop())
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown timed out")
		}
		return logBuf.String()
	}

	failOut := runCase(t, errors.New("register failed secret"), false)
	require.Empty(t, failOut)
	require.NotContains(t, failOut, profileSentinel)
	require.NotContains(t, failOut, nodeSentinel)
	require.NotContains(t, failOut, cleanupSentinel)

	retireOut := runCase(t, nil, true)
	require.Empty(t, retireOut)
	require.NotContains(t, retireOut, profileSentinel)
	require.NotContains(t, retireOut, nodeSentinel)
	require.NotContains(t, retireOut, cleanupSentinel)

	okOut := runCase(t, nil, false)
	require.Contains(t, okOut, "service is running")
	require.Contains(t, okOut, "player-steady-state-ok")
}

func TestPlayerLoadGameDataRecoversPanic(t *testing.T) {
	t.Parallel()
	err := loadGameData(filepath.Join(t.TempDir(), "missing-secret-gamedata-dir"))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "missing-secret-gamedata-dir")
}

func TestPlayerStartupFailureCLIContract(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "player-startup-helper" {
		os.Args = append([]string{"player"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}
	t.Parallel()

	binary, err := os.Executable()
	require.NoError(t, err)

	loadDir := t.TempDir()
	const loadSentinel = "R57-PLAYER-LOAD-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(loadDir, "config.yaml"),
		[]byte("password: "+loadSentinel+"\nsource: postgresql://u:pass@127.0.0.1:1/db\nbroken: [\n"), 0o600))

	scanDir := t.TempDir()
	const scanSentinel = "R57-PLAYER-SCAN-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(scanDir, "config.yaml"),
		[]byte("data: \""+scanSentinel+"\"\n"), 0o600))

	reqDir := t.TempDir()
	const reqSentinel = "R57-PLAYER-REQ-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(reqDir, "config.yaml"),
		[]byte("label:\n  node: \""+reqSentinel+"\"\n"), 0o600))

	cases := []struct {
		name      string
		args      []string
		env       []string
		wantCode  int
		wantStage string
		forbidden []string
	}{
		{
			name:      "config_load",
			args:      []string{"-conf", loadDir},
			wantCode:  1,
			wantStage: startup.StageConfigLoad,
			forbidden: []string{loadSentinel, loadDir, "postgresql://", "panic"},
		},
		{
			name:      "config_scan",
			args:      []string{"-conf", scanDir},
			wantCode:  1,
			wantStage: startup.StageConfigScan,
			forbidden: []string{scanSentinel, scanDir, "panic"},
		},
		{
			name:      "config_required",
			args:      []string{"-conf", reqDir},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{reqSentinel, reqDir, "panic"},
		},
		{
			name:      "invalid_mode",
			args:      []string{"-conf", reqDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=R57-MODE-SECRET"},
			wantCode:  1,
			wantStage: startup.StageMode,
			forbidden: []string{"R57-MODE-SECRET", reqDir, "panic"},
		},
		{
			name:      "invalid_flag",
			args:      []string{"-unknown=R57-ARG-SECRET"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"R57-ARG-SECRET", "unknown", "panic"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmdArgs := append([]string{"-test.run=^TestPlayerStartupFailureCLIContract$", "--", "player-startup-helper"}, tc.args...)
			cmd := exec.CommandContext(t.Context(), binary, cmdArgs...) // #nosec G204 -- Re-exec this test binary with private fixtures.
			cmd.Env = tc.env
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, tc.wantCode, exitErr.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "player startup failed stage="+tc.wantStage+"\n", stderr.String())
			for _, bad := range tc.forbidden {
				require.NotContains(t, stderr.String(), bad)
			}
		})
	}

	for _, flagArg := range []string{"-h", "--help"} {
		t.Run("help_"+flagArg, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestPlayerStartupFailureCLIContract$", "--", "player-startup-helper", flagArg) // #nosec G204 -- Re-exec this test binary with fixed help flag.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), "Usage of player:")
			require.Contains(t, stderr.String(), "-conf")
			require.Contains(t, stderr.String(), "-gamedata")
		})
	}
}

//nolint:paralleltest // mutates process env.
func TestPlayerInvalidServerIDRejectedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	yaml := `label:
  service: "roma.player.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "player-0"
trace:
  endpoint: "otel:4318"
log:
  type: "json"
  level: "error"
server:
  health: "0.0.0.0:8000"
  http:
    addr: "127.0.0.1:8100"
  grpc:
    addr: "127.0.0.1:9100"
data:
  postgresql:
    source: "postgresql://127.0.0.1:1/pantheon"
    database: "pantheon"
  mongo:
    source: "127.0.0.1:1/pantheon"
    database: "pantheon"
  redis:
    addr: "127.0.0.1:1"
etcd:
  endpoints:
    - "127.0.0.1:2379"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600))

	for _, bad := range []string{"", "0", "-1", "+1", "01", " 7", "abc", "9223372036854775808"} {
		for _, mode := range []string{"verify", "init"} {
			t.Run("sid="+bad+"_mode="+mode, func(t *testing.T) {
				t.Setenv("PANTHEON_SCHEMA_MODE", mode)
				t.Setenv(startup.EnvServerID, bad)
				err := run([]string{"-conf", dir})
				require.Error(t, err)
				stage, ok := startup.StageOf(err)
				require.True(t, ok)
				require.Equal(t, startup.StageConfigRequired, stage)
			})
		}
	}

	t.Run("valid_explicit_sid_7_passes_config_load", func(t *testing.T) {
		t.Setenv(startup.EnvServerID, "7")
		var bc conf.Bootstrap
		var rc conf.Registry
		require.NoError(t, loadPlayerConfig(dir, &bc, &rc))
		require.NoError(t, validatePlayerBootstrap(&bc, &rc, false))
		sid, err := startup.ServerIDFromEnv()
		require.NoError(t, err)
		require.Equal(t, startup.ServerID(7), sid)
	})
}

//nolint:paralleltest // mutates process env.
func TestPlayerMultiSIDAndSwitchConflictsRejectedBeforeSchema(t *testing.T) {
	dir := t.TempDir()
	yaml := `label:
  service: "roma.player.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "player-0"
trace:
  endpoint: "otel:4318"
log:
  type: "json"
  level: "error"
server:
  health: "0.0.0.0:8000"
  http:
    addr: "127.0.0.1:8100"
  grpc:
    addr: "127.0.0.1:9100"
data:
  postgresql:
    source: "postgresql://127.0.0.1:1/pantheon"
    database: "pantheon"
  mongo:
    source: "127.0.0.1:1/pantheon"
    database: "pantheon"
  redis:
    addr: "127.0.0.1:1"
etcd:
  endpoints:
    - "127.0.0.1:2379"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600))

	cases := []struct {
		name string
		env  map[string]string
	}{
		{name: "invalid_multi_sid_0", env: map[string]string{startup.EnvMultiSID: "0"}},
		{name: "invalid_multi_sid_empty", env: map[string]string{startup.EnvMultiSID: ""}},
		{name: "invalid_multi_sid_true", env: map[string]string{startup.EnvMultiSID: "true"}},
		{name: "single_server_profile_sources_1", env: map[string]string{startup.EnvServerID: "7", crossprofile.EnvProfileSources: "1"}},
		{name: "single_server_profile_sources_empty", env: map[string]string{crossprofile.EnvProfileSources: ""}},
		{name: "multi_sid_profile_sources_empty", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: ""}},
		{name: "multi_sid_profile_sources_self", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "7"}},
		{name: "multi_sid_profile_sources_dup", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "1,1"}},
		{name: "multi_sid_profile_sources_noncan", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "01"}},
		{name: "multi_sid_delivery_conflict_sid1", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "1", settlement.DeliveryEnv: "1"}},
		{name: "multi_sid_delivery_conflict_sid7", env: map[string]string{startup.EnvMultiSID: "1", startup.EnvServerID: "7", settlement.DeliveryEnv: "1"}},
		{name: "invalid_delivery_env", env: map[string]string{settlement.DeliveryEnv: "true"}},
	}

	for _, tc := range cases {
		for _, mode := range []string{"verify", "init"} {
			t.Run(tc.name+"_mode="+mode, func(t *testing.T) {
				t.Setenv("PANTHEON_SCHEMA_MODE", mode)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				err := run([]string{"-conf", dir})
				require.Error(t, err)
				stage, ok := startup.StageOf(err)
				require.True(t, ok)
				require.Equal(t, startup.StageConfigRequired, stage)
			})
		}
	}
}

//nolint:paralleltest // mutates global profile.SetGRPCEndpoint.
func TestPlayerNewAppRegistersSIDMetadataAndRejectsInvalidSID(t *testing.T) {
	node := new(shutdownNode)
	manager, cleanup := life.NewManager(slog.Default(), node, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) {
		return &shutdownPlayer{}, false, nil
	})
	defer func() { _ = cleanup() }()

	web := func() *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
	gate := admission.New(node)
	label := &conf.Label{Service: "roma.player.service", Profile: "DEV", Color: "blue", Version: "v0.0.1", Node: "player-7"}

	_, err := newApp(web(), rpc, &health.Server{Server: web()}, label, &stubRegistrar{}, node, &core.Manager{Manager: manager}, gate, startup.ServerID(0))
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	reg := &stubRegistrar{registered: make(chan struct{})}
	app, err := newApp(web(), rpc, &health.Server{Server: web()}, label, reg, node, &core.Manager{Manager: manager}, gate, startup.ServerID(7))
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	select {
	case <-reg.registered:
	case err := <-done:
		t.Fatalf("app exited before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}

	reg.mu.Lock()
	inst := reg.instance
	reg.mu.Unlock()
	require.NotNil(t, inst)
	require.Equal(t, "7", inst.Metadata[metadataSIDKey])
	require.Equal(t, node.BootID(), inst.Metadata["pantheon.boot"])

	require.NoError(t, app.Stop())
	require.NoError(t, <-done)
}
