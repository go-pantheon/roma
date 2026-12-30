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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestRoomConfigSnapshotValidationAndLogRestoration(t *testing.T) {
	t.Setenv("PANTHEON_NODE", "room-0")
	t.Setenv("PANTHEON_MONGO_SOURCE", "pantheon:pw@127.0.0.1:27017/pantheon")
	t.Setenv("PANTHEON_MONGO_DATABASE", "pantheon")
	t.Setenv("PANTHEON_MONGO_DIAL_TIMEOUT", "5s")
	t.Setenv("PANTHEON_REDIS_ADDR", "127.0.0.1:6379")
	t.Setenv("PANTHEON_REDIS_DIAL_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_READ_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_WRITE_TIMEOUT", "2s")
	t.Setenv("PANTHEON_ETCD_ENDPOINT", "127.0.0.1:2379")
	t.Setenv(guild.EnvMongoSource, "pantheon_guild:secret-guild-pass@127.0.0.1:27017/pantheon_guild")
	t.Setenv(guild.EnvCollectionUUID, "0123456789abcdef0123456789abcdef")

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
	require.NoError(t, loadRoomConfig(absConf, &bc, &rc))
	require.NoError(t, validateRoomBootstrap(&bc, &rc))
	require.Equal(t, "roma.room.service", bc.GetLabel().GetService())
	require.Equal(t, "127.0.0.1:6379", bc.GetData().GetRedis().GetAddr())

	// Normal logging must remain active after snapshot load.
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("room-normal-log")
	log.Print("room-std-log")
	require.Contains(t, slogBuf.String(), "room-normal-log")
	require.Contains(t, stdBuf.String(), "room-std-log")
}

//nolint:paralleltest // mutates process env.
func TestRoomRequiredValidatedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("{}\n"), 0o600))
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")

	err := run([]string{"-conf", dir})
	require.Error(t, err)
	stage, ok := startup.StageOf(err)
	require.True(t, ok)
	require.Equal(t, startup.StageConfigRequired, stage)
}

//nolint:paralleltest // mutates process env.
func TestRoomMissingEtcdRejectedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	yaml := `label:
  service: "roma.room.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "room-0"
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

const validRoomStartupYAML = `label:
  service: "roma.room.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "room-0"
  language: "en"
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
  mongo:
    source: "pantheon:R60-ROOM-MONGO-SECRET@127.0.0.1:1/pantheon"
    database: "pantheon"
  redis:
    addr: "127.0.0.1:1"
etcd:
  endpoints:
    - "127.0.0.1:2379"
`

func TestRoomServerDoesNotDependOnGameData(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../../../..")
	require.NoError(t, err)

	listDeps := func(pkg string) []string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", pkg) // #nosec G204 -- Fixed module package arguments.
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none")
		out, cmdErr := cmd.CombinedOutput()
		require.NoError(t, cmdErr, "go list -deps %s failed: %s", pkg, string(out))
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}

	roomDeps := listDeps("./app/room/cmd/server")
	for _, dep := range roomDeps {
		require.NotEqual(t, "github.com/go-pantheon/roma/gamedata", dep)
		require.False(t, strings.HasPrefix(dep, "github.com/go-pantheon/roma/gamedata/"), "unexpected gamedata dep: %s", dep)
		require.False(t, strings.HasPrefix(dep, "github.com/go-pantheon/roma/gen/gamedata"), "unexpected gen/gamedata dep: %s", dep)
	}

	playerDeps := listDeps("./app/player/cmd/server")
	require.Contains(t, playerDeps, "github.com/go-pantheon/roma/gamedata")
}

//nolint:paralleltest // mutates process env.
func TestRoomValidConfigReachesSchemaVerifyAcrossGameDataModes(t *testing.T) {
	confDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(validRoomStartupYAML), 0o600))

	validCatalog, err := filepath.Abs("../../../../gen/gamedata/json")
	require.NoError(t, err)
	emptyDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "missing-room-gamedata-secret")
	badPrizeDir := filepath.Join(t.TempDir(), "bad-prize-room-gamedata-secret")
	require.NoError(t, os.MkdirAll(badPrizeDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(badPrizeDir, "RechargeProduct.json"),
		[]byte(`[{"ID":1,"ProductID":101,"Price":100,"Prize":{}}]`+"\n"),
		0o600,
	))

	for _, key := range []string{"PANTHEON_SCHEMA_MODE", "PANTHEON_USER_UUID", "PANTHEON_SPACES_UUID"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	cases := []struct {
		name      string
		args      []string
		forbidden []string
	}{
		{
			name: "omitted_gamedata",
			args: []string{"-conf", confDir},
		},
		{
			name: "valid_gamedata",
			args: []string{"-conf", confDir, "-gamedata", validCatalog},
		},
		{
			name: "empty_gamedata",
			args: []string{"-conf", confDir, "-gamedata", emptyDir},
		},
		{
			name:      "missing_gamedata",
			args:      []string{"-conf", confDir, "-gamedata", missingDir},
			forbidden: []string{"missing-room-gamedata-secret", missingDir},
		},
		{
			name:      "bad_prize_gamedata",
			args:      []string{"-conf", confDir, "-gamedata", badPrizeDir},
			forbidden: []string{"bad-prize-room-gamedata-secret", badPrizeDir},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runErr := run(tc.args)
			require.Error(t, runErr)
			stage, ok := startup.StageOf(runErr)
			require.True(t, ok)
			require.Equal(t, startup.StageSchemaVerify, stage)
			for _, bad := range tc.forbidden {
				require.NotContains(t, runErr.Error(), bad)
			}
		})
	}
}

type roomLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *roomLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *roomLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type roomStubRegistrar struct {
	registerErr error
	onRegister  func()
	registered  chan struct{}
	mu          sync.Mutex
	instance    *registry.ServiceInstance
}

func (r *roomStubRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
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

func (*roomStubRegistrar) Deregister(context.Context, *registry.ServiceInstance) error { return nil }

//nolint:paralleltest // mutates default slog, stdlib log, runtime gate, and gRPC endpoint.
func TestRoomRuntimeLogGateRegisterFailureAndSuccess(t *testing.T) {
	const (
		profileSentinel = "R57-ROOM-PROFILE-SENTINEL"
		nodeSentinel    = "R57-ROOM-NODE-SENTINEL"
		cleanupSentinel = "R57-ROOM-CLEANUP-SENTINEL"
	)

	runCase := func(t *testing.T, registerErr error, retireOnRegister bool) string {
		t.Helper()
		var logBuf roomLockedBuffer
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
		rooms, cleanup := biz.NewRoomUseCase(&shutdownRooms{}, node)
		defer cleanup()

		web := func() *http.Server {
			return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
		}
		rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
		reg := &roomStubRegistrar{registerErr: registerErr, registered: make(chan struct{})}
		if retireOnRegister {
			reg.onRegister = node.Retire
		}
		gate := admission.New(node)
		app, err := newApp(web(), rpc, &health.Server{Server: web()}, &conf.Label{
			Service: "roma.room.service",
			Profile: profileSentinel,
			Node:    nodeSentinel,
		}, reg, placement.Shard{Count: 1}, node, rooms, nil, gate, startup.ServerID(startup.DefaultServerID))
		require.NoError(t, err)

		if registerErr != nil {
			err = app.Run()
			require.Error(t, err)
			slog.Error("room cleanup failed", "error", cleanupSentinel)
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
			require.NoError(t, app.Stop())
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
		gatedLogger.Info("room-steady-state-ok")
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
	require.Contains(t, okOut, "room-steady-state-ok")
}

func TestRoomStartupFailureCLIContract(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "room-startup-helper" {
		os.Args = append([]string{"room"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}
	t.Parallel()

	binary, err := os.Executable()
	require.NoError(t, err)

	loadDir := t.TempDir()
	const loadSentinel = "R57-ROOM-LOAD-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(loadDir, "config.yaml"),
		[]byte("password: "+loadSentinel+"\nsource: mongodb://u:pass@127.0.0.1:1/db\nbroken: [\n"), 0o600))

	scanDir := t.TempDir()
	const scanSentinel = "R57-ROOM-SCAN-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(scanDir, "config.yaml"),
		[]byte("data: \""+scanSentinel+"\"\n"), 0o600))

	reqDir := t.TempDir()
	const reqSentinel = "R57-ROOM-REQ-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(reqDir, "config.yaml"),
		[]byte("label:\n  node: \""+reqSentinel+"\"\n"), 0o600))

	validDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(validDir, "config.yaml"), []byte(validRoomStartupYAML), 0o600))
	validCatalog, err := filepath.Abs("../../../../gen/gamedata/json")
	require.NoError(t, err)
	emptyCatalog := t.TempDir()
	missingCatalog := filepath.Join(t.TempDir(), "R60-ROOM-MISSING-GAMEDATA-SECRET")
	badPrizeCatalog := filepath.Join(t.TempDir(), "R60-ROOM-BADPRIZE-GAMEDATA-SECRET")
	require.NoError(t, os.MkdirAll(badPrizeCatalog, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(badPrizeCatalog, "RechargeProduct.json"),
		[]byte(`[{"ID":1,"ProductID":101,"Price":100,"Prize":{}}]`+"\n"),
		0o600,
	))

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
			forbidden: []string{loadSentinel, loadDir, "mongodb://", "panic"},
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
			name:      "init_mode_rejected",
			args:      []string{"-conf", reqDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=init"},
			wantCode:  1,
			wantStage: startup.StageMode,
			forbidden: []string{reqDir, "panic"},
		},
		{
			name:      "invalid_flag",
			args:      []string{"-bad=R57-ROOM-ARG-SECRET"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"R57-ROOM-ARG-SECRET", "bad", "panic"},
		},
		{
			name:      "missing_gamedata_value",
			args:      []string{"-gamedata"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"gamedata", "panic"},
		},
		{
			name:      "schema_verify_omitted_gamedata",
			args:      []string{"-conf", validDir},
			env:       []string{},
			wantCode:  1,
			wantStage: startup.StageSchemaVerify,
			forbidden: []string{"R60-ROOM-MONGO-SECRET", validDir, "127.0.0.1:2379", "panic"},
		},
		{
			name:      "schema_verify_valid_gamedata",
			args:      []string{"-conf", validDir, "-gamedata", validCatalog},
			env:       []string{},
			wantCode:  1,
			wantStage: startup.StageSchemaVerify,
			forbidden: []string{"R60-ROOM-MONGO-SECRET", validDir, validCatalog, "panic"},
		},
		{
			name:      "schema_verify_empty_gamedata",
			args:      []string{"-conf", validDir, "-gamedata", emptyCatalog},
			env:       []string{},
			wantCode:  1,
			wantStage: startup.StageSchemaVerify,
			forbidden: []string{"R60-ROOM-MONGO-SECRET", validDir, emptyCatalog, "panic"},
		},
		{
			name:      "schema_verify_missing_gamedata",
			args:      []string{"-conf", validDir, "-gamedata", missingCatalog},
			env:       []string{},
			wantCode:  1,
			wantStage: startup.StageSchemaVerify,
			forbidden: []string{"R60-ROOM-MONGO-SECRET", "R60-ROOM-MISSING-GAMEDATA-SECRET", validDir, missingCatalog, "panic"},
		},
		{
			name:      "schema_verify_bad_prize_gamedata",
			args:      []string{"-conf", validDir, "-gamedata", badPrizeCatalog},
			env:       []string{},
			wantCode:  1,
			wantStage: startup.StageSchemaVerify,
			forbidden: []string{"R60-ROOM-MONGO-SECRET", "R60-ROOM-BADPRIZE-GAMEDATA-SECRET", validDir, badPrizeCatalog, "panic"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmdArgs := append([]string{"-test.run=^TestRoomStartupFailureCLIContract$", "--", "room-startup-helper"}, tc.args...)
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
			require.Equal(t, "room startup failed stage="+tc.wantStage+"\n", stderr.String())
			for _, bad := range tc.forbidden {
				require.NotContains(t, stderr.String(), bad)
			}
		})
	}

	for _, flagArg := range []string{"-h", "--help"} {
		t.Run("help_"+flagArg, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestRoomStartupFailureCLIContract$", "--", "room-startup-helper", flagArg) // #nosec G204 -- Re-exec this test binary with fixed help flag.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), "Usage of room:")
			require.Contains(t, stderr.String(), "-conf")
			require.Contains(t, stderr.String(), "-gamedata")
		})
	}
}

//nolint:paralleltest // mutates process env.
func TestRoomInvalidServerIDRejectedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(validRoomStartupYAML), 0o600))

	for _, bad := range []string{"", "0", "-1", "+1", "01", " 7", "abc", "9223372036854775808"} {
		t.Run("sid="+bad, func(t *testing.T) {
			t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
			t.Setenv(startup.EnvServerID, bad)
			err := run([]string{"-conf", dir})
			require.Error(t, err)
			stage, ok := startup.StageOf(err)
			require.True(t, ok)
			require.Equal(t, startup.StageConfigRequired, stage)
		})
	}

	t.Run("valid_explicit_sid_7_passes_config_load", func(t *testing.T) {
		t.Setenv(startup.EnvServerID, "7")
		var bc conf.Bootstrap
		var rc conf.Registry
		require.NoError(t, loadRoomConfig(dir, &bc, &rc))
		require.NoError(t, validateRoomBootstrap(&bc, &rc))
		sid, err := startup.ServerIDFromEnv()
		require.NoError(t, err)
		require.Equal(t, startup.ServerID(7), sid)
	})
}

//nolint:paralleltest // mutates process env.
func TestRoomInvalidMultiSIDRejectedBeforeSchemaVerify(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(validRoomStartupYAML), 0o600))

	for _, bad := range []string{"", "0", "true", "2", " 1"} {
		t.Run("multi_sid="+bad, func(t *testing.T) {
			t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
			t.Setenv(startup.EnvMultiSID, bad)
			err := run([]string{"-conf", dir})
			require.Error(t, err)
			stage, ok := startup.StageOf(err)
			require.True(t, ok)
			require.Equal(t, startup.StageConfigRequired, stage)
		})
	}
}

//nolint:paralleltest // mutates global profile.SetGRPCEndpoint.
func TestRoomNewAppRegistersSIDMetadataAndRejectsInvalidSID(t *testing.T) {
	node := new(shutdownNode)
	rooms, cleanup := biz.NewRoomUseCase(&shutdownRooms{}, node)
	defer cleanup()

	web := func() *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
	gate := admission.New(node)
	label := &conf.Label{Service: "roma.room.service", Profile: "DEV", Color: "blue", Version: "v0.0.1", Node: "room-7"}

	_, err := newApp(web(), rpc, &health.Server{Server: web()}, label, &roomStubRegistrar{}, placement.Shard{Count: 1}, node, rooms, nil, gate, startup.ServerID(0))
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	reg := &roomStubRegistrar{registered: make(chan struct{})}
	app, err := newApp(web(), rpc, &health.Server{Server: web()}, label, reg, placement.Shard{Index: 0, Count: 1}, node, rooms, nil, gate, startup.ServerID(7))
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
	require.Equal(t, "0", inst.Metadata["pantheon.shard"])
	require.Equal(t, "1", inst.Metadata["pantheon.shards"])

	require.NoError(t, app.Stop())
	require.NoError(t, <-done)
}
