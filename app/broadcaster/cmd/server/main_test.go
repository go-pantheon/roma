package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

func TestTemplate(t *testing.T) {
	t.Setenv("PANTHEON_NODE", "broadcaster-0")
	t.Setenv("PANTHEON_POD_IP", "10.42.0.2")
	t.Setenv("PANTHEON_REDIS_ADDR", "cache:6379")
	t.Setenv("PANTHEON_ETCD_ENDPOINT", "registry:2379")
	var bc conf.Bootstrap
	var rc conf.Registry
	require.NoError(t, loadConfig("../../configs.tmpl", &bc, &rc))
	require.NoError(t, server.ValidateLabel(bc.Label))
	_, err := admission.NewHealthServer(server.ServiceName, bc.Label.Service, bc.Label.Node,
		bc.Server.Health, bc.Server.Http.Addr, bc.Server.Grpc.Addr)
	require.NoError(t, err)
	require.Equal(t, "cache:6379", bc.Data.Redis.Addr)
	require.Equal(t, []string{"registry:2379"}, rc.Etcd.Endpoints)
}

func TestInvalidConfigurationExit(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "invalid-config" {
		os.Args = append([]string{"broadcaster"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}
	t.Parallel()
	binary, err := os.Executable()
	require.NoError(t, err)

	loadDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(loadDir, "config.yaml"),
		[]byte("password: hidden-marker\nbroken: [\n"), 0o600))
	scanDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(scanDir, "config.yaml"),
		[]byte("data: \"hidden-scan-marker\"\n"), 0o600))
	reqDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(reqDir, "config.yaml"),
		[]byte("label:\n  node: \"hidden-req-marker\"\n"), 0o600))

	missingEtcdDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(missingEtcdDir, "config.yaml"), []byte(`label:
  service: "roma.broadcaster.service"
  profile: "DEV"
  color: "local"
  version: "v0.0.1"
  node: "broadcaster-0"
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
  redis:
    addr: "127.0.0.1:6379"
`), 0o600))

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
			env:       []string{"PANTHEON_SCHEMA_MODE=verify"},
			wantCode:  1,
			wantStage: startup.StageConfigLoad,
			forbidden: []string{"hidden-marker", loadDir, "panic"},
		},
		{
			name:      "config_scan",
			args:      []string{"-conf", scanDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=verify"},
			wantCode:  1,
			wantStage: startup.StageConfigScan,
			forbidden: []string{"hidden-scan-marker", scanDir, "panic"},
		},
		{
			name:      "config_required",
			args:      []string{"-conf", reqDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=verify"},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-req-marker", reqDir, "panic"},
		},
		{
			name:      "missing_etcd_config_required",
			args:      []string{"-conf", missingEtcdDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=verify"},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{missingEtcdDir, "broadcaster-0", "panic"},
		},
		{
			name:      "invalid_mode",
			args:      []string{"-conf", reqDir},
			env:       []string{"PANTHEON_SCHEMA_MODE=init"},
			wantCode:  1,
			wantStage: startup.StageMode,
			forbidden: []string{reqDir, "panic"},
		},
		{
			name:      "invalid_flag",
			args:      []string{"-bad=hidden-arg-marker"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"hidden-arg-marker", "bad", "panic"},
		},
		{
			name: "invalid_multi_sid",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-multisid-color",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_MULTI_SID=true",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-multisid-color", "broadcaster-0", "PANTHEON_MULTI_SID", "panic"},
		},
		{
			name: "invalid_sid",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-sid-color",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_MULTI_SID=1",
				"PANTHEON_SID=07",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-sid-color", "broadcaster-0", "PANTHEON_SID", "07", "panic"},
		},
		{
			name: "invalid_broadcast_discovery_empty",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-disc-color",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_DISCOVERY=",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-disc-color", "broadcaster-0", "PANTHEON_BROADCAST_DISCOVERY", "panic"},
		},
		{
			name: "invalid_broadcast_discovery_value",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-disc-val",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_DISCOVERY=true",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-disc-val", "broadcaster-0", "PANTHEON_BROADCAST_DISCOVERY", "panic"},
		},
		{
			name: "broadcast_discovery_and_static_coexist",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-coexist-color",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_DISCOVERY=1",
				"PANTHEON_BROADCAST_GATES=127.0.0.1:9100",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"hidden-coexist-color", "127.0.0.1:9100", "PANTHEON_BROADCAST_GATES", "panic"},
		},
		{
			name: "broadcast_discovery_invalid_label_color",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=BadColor_R76",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_DISCOVERY=1",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"BadColor_R76", "broadcaster-0", "panic"},
		},
		{
			name: "broadcast_discovery_invalid_label_profile",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_PROFILE=-BadProfile",
				"PANTHEON_COLOR=blue",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_DISCOVERY=1",
			},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"-BadProfile", "broadcaster-0", "panic"},
		},
		{
			name: "dependency_init_after_xlog",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-xlog-color-marker",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_CALLERS=hidden-caller-marker",
			},
			wantCode:  1,
			wantStage: startup.StageDependencyInit,
			forbidden: []string{"hidden-xlog-color-marker", "hidden-caller-marker", "broadcaster-0", "10.42.0.2", "panic"},
		},
		{
			name: "dependency_init_bad_redis_addr_no_stderr_leak",
			args: []string{"-conf", "../../configs.tmpl"},
			env: []string{
				"PANTHEON_SCHEMA_MODE=verify",
				"PANTHEON_NODE=broadcaster-0",
				"PANTHEON_POD_IP=10.42.0.2",
				"PANTHEON_COLOR=hidden-redis-color",
				"PANTHEON_REDIS_ADDR=127.0.0.1:R57_REDIS_SENTINEL:6379",
				"PANTHEON_REDIS_DIAL_TIMEOUT=0.05s",
				"PANTHEON_ETCD_ENDPOINT=127.0.0.1:2379",
				"PANTHEON_BROADCAST_CALLERS=127.0.0.1",
			},
			wantCode:  1,
			wantStage: startup.StageDependencyInit,
			forbidden: []string{"R57_REDIS_SENTINEL", "hidden-redis-color", "broadcaster-0", "redis:", "panic"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmdArgs := append([]string{"-test.run=^TestInvalidConfigurationExit$", "--", "invalid-config"}, tc.args...)
			cmd := exec.CommandContext(t.Context(), binary, cmdArgs...) // #nosec G204 -- Re-exec this test binary with a private fixture.
			cmd.Env = tc.env
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, tc.wantCode, exit.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "broadcaster startup failed stage="+tc.wantStage+"\n", stderr.String())
			for _, bad := range tc.forbidden {
				require.NotContains(t, stderr.String(), bad)
			}
		})
	}

	for _, flagArg := range []string{"-h", "--help"} {
		t.Run("help_"+flagArg, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestInvalidConfigurationExit$", "--", "invalid-config", flagArg) // #nosec G204 -- Re-exec this test binary with fixed help flag.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), "Usage of broadcaster:")
			require.Contains(t, stderr.String(), "-conf")
			require.Contains(t, stderr.String(), "-gamedata")
		})
	}
}

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestLoadConfigRestoresLogs(t *testing.T) {
	t.Setenv("PANTHEON_NODE", "broadcaster-0")
	t.Setenv("PANTHEON_POD_IP", "10.42.0.2")
	t.Setenv("PANTHEON_REDIS_ADDR", "cache:6379")
	t.Setenv("PANTHEON_ETCD_ENDPOINT", "registry:2379")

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

	var bc conf.Bootstrap
	var rc conf.Registry
	require.NoError(t, loadConfig("../../configs.tmpl", &bc, &rc))
	require.NoError(t, validateBroadcasterBootstrap(&bc, &rc))
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("broadcaster-normal-log")
	log.Print("broadcaster-std-log")
	require.Contains(t, slogBuf.String(), "broadcaster-normal-log")
	require.Contains(t, stdBuf.String(), "broadcaster-std-log")
}

type broadcasterLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *broadcasterLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *broadcasterLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type broadcasterStubRegistrar struct {
	registerErr error
	onRegister  func()
	registered  chan struct{}
}

func (r *broadcasterStubRegistrar) Register(context.Context, *registry.ServiceInstance) error {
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

func (*broadcasterStubRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	return nil
}

//nolint:paralleltest // mutates default slog, stdlib log, runtime gate, and gRPC endpoint.
func TestBroadcasterRuntimeLogGateRegisterFailureAndSuccess(t *testing.T) {
	const (
		profileSentinel = "R57-BROADCASTER-PROFILE-SENTINEL"
		nodeSentinel    = "broadcaster-R57-NODE-SENTINEL"
		cleanupSentinel = "R57-BROADCASTER-CLEANUP-SENTINEL"
	)

	runCase := func(t *testing.T, registerErr error, retireOnRegister bool) string {
		t.Helper()
		var logBuf broadcasterLockedBuffer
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

		node := new(appNode)
		gate := admission.New(node)
		web := func(port string) *http.Server {
			return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
		}
		rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
		hs := &health.Server{Server: web("8000")}
		reg := &broadcasterStubRegistrar{registerErr: registerErr, registered: make(chan struct{})}
		if retireOnRegister {
			reg.onRegister = node.Retire
		}
		label := &conf.Label{
			Service: server.ServiceName,
			Version: "v1",
			Profile: profileSentinel,
			Color:   "blue",
			Node:    nodeSentinel,
		}
		app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate, core.SingleServerScope())
		require.NoError(t, err)

		if registerErr != nil {
			err = app.Run()
			require.Error(t, err)
			slog.Error("broadcaster cleanup failed", "error", cleanupSentinel)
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
			gatedLogger.Info("broadcaster-steady-state-ok")
			return bytes.Contains([]byte(logBuf.String()), []byte("broadcaster-steady-state-ok"))
		}, 5*time.Second, 5*time.Millisecond)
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
	require.Contains(t, okOut, "broadcaster-steady-state-ok")
}

type appNode struct{ retired atomic.Bool }

func (*appNode) BootID() string                                { return "ABCDEFGHIJKLMNOPQRSTUVWXYZ" }
func (n *appNode) Valid() bool                                 { return !n.retired.Load() }
func (n *appNode) Retire()                                     { n.retired.Store(true) }
func (n *appNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type appRegistry struct {
	registered chan *registry.ServiceInstance
	gate       *admission.Gate
	failure    error
	stopped    admission.Status
}

func (r *appRegistry) Register(_ context.Context, s *registry.ServiceInstance) error {
	r.registered <- s
	return nil
}

func (r *appRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	r.stopped = r.gate.Status()
	return r.failure
}

//nolint:paralleltest // newApp sets the process-wide gRPC endpoint.
func TestBroadcasterLifecycle(t *testing.T) {
	for _, mode := range []string{"normal", "deregister failure", "retired"} {
		t.Run(mode, func(t *testing.T) {
			node := new(appNode)
			gate := admission.New(node)
			reg := &appRegistry{gate: gate, registered: make(chan *registry.ServiceInstance, 1)}
			if mode == "deregister failure" {
				reg.failure = errors.New("deregister failed")
			}
			web := func(port string) *http.Server {
				return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
			}
			rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
			hs := &health.Server{Server: web("8000")}
			label := &conf.Label{Service: server.ServiceName, Version: "v1", Profile: "DEV", Color: "blue", Node: "broadcaster-0"}
			app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate, core.SingleServerScope())
			require.NoError(t, err)
			ready := func(want int) {
				t.Helper()
				w := httptest.NewRecorder()
				hs.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/readyz", nil))
				require.Equal(t, want, w.Code)
			}
			ready(503)
			result := make(chan error, 1)
			go func() { result <- app.Run() }()
			select {
			case s := <-reg.registered:
				require.Equal(t, node.BootID(), s.ID)
				require.Equal(t, "roma.broadcaster.service", s.Name)
				require.Equal(t, map[string]string{"svc": s.Name, "ver": "v1", "profile": "DEV", "color": "blue",
					"node": "broadcaster-0", "pantheon.boot": s.ID}, s.Metadata)
				require.ElementsMatch(t, []string{"http://10.42.0.2:8000", "http://10.42.0.2:8100", "grpc://10.42.0.2:9100"}, s.Endpoints)
			case err := <-result:
				t.Fatalf("stopped before registration: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("registration timed out")
			}
			gate.Refresh(t.Context(), func(context.Context) error { return nil })
			ready(200)
			want := reg.failure
			state := "drained"
			if mode == "retired" {
				node.Retire()
				want, state = ownership.ErrFenced, "failed"
			} else {
				require.NoError(t, app.Stop())
			}
			select {
			case err := <-result:
				require.ErrorIs(t, err, want)
				require.Equal(t, state, reg.stopped.State)
				ready(503)
			case <-time.After(6 * time.Second):
				t.Fatal("shutdown timed out")
			}
		})
	}
}

// delayedAddrListener pauses kratos/grpc.Server.Start right before Serve(lis),
// deterministically reproducing Kratos's wg.Done-before-Start fast-stop race.
type delayedAddrListener struct {
	net.Listener
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *delayedAddrListener) Addr() net.Addr {
	l.once.Do(func() {
		close(l.entered)
		<-l.release
	})
	return l.Listener.Addr()
}

//nolint:paralleltest // newApp sets the process-wide gRPC endpoint.
func TestBroadcasterFastStopBeforeGRPCServe(t *testing.T) {
	node := new(appNode)
	gate := admission.New(node)
	reg := &appRegistry{gate: gate, registered: make(chan *registry.ServiceInstance, 1)}
	web := func(port string) *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
	}
	lis := &delayedAddrListener{
		Listener: bufconn.Listen(1024),
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	rpc := grpc.NewServer(grpc.Listener(lis), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
	hs := &health.Server{Server: web("8000")}
	label := &conf.Label{Service: server.ServiceName, Version: "v1", Profile: "DEV", Color: "blue", Node: "broadcaster-0"}
	app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate, core.SingleServerScope())
	require.NoError(t, err)

	result := make(chan error, 1)
	go func() { result <- app.Run() }()

	select {
	case <-reg.registered:
	case err := <-result:
		t.Fatalf("stopped before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}
	select {
	case <-lis.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("gRPC Start did not reach pre-Serve hook")
	}

	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	require.NoError(t, app.Stop())

	// Confirm rpc.GracefulStop() has completed while rpc.Start is still paused
	// before Serve(lis), then release Start so Serve deterministically hits
	// grpc.ErrServerStopped.
	probeLis := bufconn.Listen(1)
	require.NoError(t, probeLis.Close())
	require.Eventually(t, func() bool {
		return errors.Is(rpc.Serve(probeLis), googlegrpc.ErrServerStopped)
	}, 5*time.Second, time.Millisecond)
	close(lis.release)

	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown timed out")
	}
	require.NoError(t, gate.Err())
	require.Equal(t, "drained", reg.stopped.State)
	require.False(t, gate.Ready())
	w := httptest.NewRecorder()
	hs.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/readyz", nil))
	require.Equal(t, 503, w.Code)
}

//nolint:paralleltest // newApp sets the process-wide gRPC endpoint.
func TestBroadcasterPreservesStartupGRPCError(t *testing.T) {
	node := new(appNode)
	gate := admission.New(node)
	reg := &appRegistry{gate: gate, registered: make(chan *registry.ServiceInstance, 1)}
	web := func(port string) *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
	rpc.GracefulStop()
	hs := &health.Server{Server: web("8000")}
	label := &conf.Label{Service: server.ServiceName, Version: "v1", Profile: "DEV", Color: "blue", Node: "broadcaster-0"}
	app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate, core.SingleServerScope())
	require.NoError(t, err)

	result := make(chan error, 1)
	go func() { result <- app.Run() }()

	select {
	case err := <-result:
		require.ErrorIs(t, err, googlegrpc.ErrServerStopped)
		require.Equal(t, "failed", gate.Status().State)
	case <-time.After(5 * time.Second):
		t.Fatal("startup failure timed out")
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestInvalidBroadcastGatesRejectsStartup(t *testing.T) {
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
	for _, bad := range []string{
		"",
		"   ",
		"not-an-endpoint",
		"[::1]:9001",
		"127.0.0.1:9001,127.0.0.1:9001",
	} {
		t.Run("val="+bad, func(t *testing.T) {
			t.Setenv("PANTHEON_BROADCAST_GATES", bad)
			err := run("../../configs.tmpl")
			require.Error(t, err)
		})
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestInvalidBroadcastDiscoveryRejectsStartup(t *testing.T) {
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
	for _, bad := range []string{"", " ", "0", "true", " 1"} {
		t.Run("val="+bad, func(t *testing.T) {
			t.Setenv("PANTHEON_BROADCAST_DISCOVERY", bad)
			err := run("../../configs.tmpl")
			require.Error(t, err)
			stage, ok := startup.StageOf(err)
			require.True(t, ok)
			require.Equal(t, startup.StageConfigRequired, stage)
		})
	}
	t.Run("coexist_with_static_gates", func(t *testing.T) {
		t.Setenv("PANTHEON_BROADCAST_DISCOVERY", "1")
		t.Setenv("PANTHEON_BROADCAST_GATES", "127.0.0.1:9001")
		err := run("../../configs.tmpl")
		require.Error(t, err)
		stage, ok := startup.StageOf(err)
		require.True(t, ok)
		require.Equal(t, startup.StageConfigRequired, stage)
	})
}

//nolint:paralleltest // newApp sets the process-wide gRPC endpoint.
func TestBroadcasterNewAppMetadataAndValidInstance(t *testing.T) {
	cases := []struct {
		name      string
		scope     core.Scope
		wantKeys  int
		wantSID   string
		multiMode bool
	}{
		{
			name:      "single_server_default",
			scope:     core.SingleServerScope(),
			wantKeys:  6,
			multiMode: false,
		},
		{
			name:      "single_server_explicit_sid7",
			scope:     core.Scope{MultiSID: false, SID: startup.ServerID(7), Color: "blue"},
			wantKeys:  6,
			multiMode: false,
		},
		{
			name:      "multi_sid_1",
			scope:     core.MultiSIDScope(1, "blue"),
			wantKeys:  7,
			wantSID:   "1",
			multiMode: true,
		},
		{
			name:      "multi_sid_7",
			scope:     core.MultiSIDScope(7, "blue"),
			wantKeys:  7,
			wantSID:   "7",
			multiMode: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := new(appNode)
			gate := admission.New(node)
			reg := &appRegistry{gate: gate, registered: make(chan *registry.ServiceInstance, 1)}
			web := func(port string) *http.Server {
				return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
			}
			rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
			hs := &health.Server{Server: web("8000")}
			label := &conf.Label{Service: server.ServiceName, Version: "v1", Profile: "DEV", Color: "blue", Node: "broadcaster-0"}

			app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate, tc.scope)
			require.NoError(t, err)

			result := make(chan error, 1)
			go func() { result <- app.Run() }()

			var registered *registry.ServiceInstance
			select {
			case registered = <-reg.registered:
			case err := <-result:
				t.Fatalf("stopped before registration: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("registration timed out")
			}

			require.Len(t, registered.Metadata, tc.wantKeys)
			if tc.multiMode {
				require.Equal(t, tc.wantSID, registered.Metadata[metadataSIDKey])
			} else {
				_, hasSID := registered.Metadata[metadataSIDKey]
				require.False(t, hasSID)
			}
			require.True(t, admission.ValidInstance(registered, node.BootID(), tc.multiMode))
			require.False(t, admission.ValidInstance(registered, node.BootID(), !tc.multiMode))

			gate.Refresh(t.Context(), func(context.Context) error { return nil })
			require.NoError(t, app.Stop())
			select {
			case err := <-result:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown timed out")
			}
		})
	}

	// Invalid multi-SID scopes must fail before app creation.
	node := new(appNode)
	gate := admission.New(node)
	web := func(port string) *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "10.42.0.2:" + port}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "10.42.0.2:9100"}))
	hs := &health.Server{Server: web("8000")}
	label := &conf.Label{Service: server.ServiceName, Version: "v1", Profile: "DEV", Color: "blue", Node: "broadcaster-0"}
	for _, bad := range []core.Scope{
		core.MultiSIDScope(0, "blue"),
		core.MultiSIDScope(7, ""),
		core.MultiSIDScope(7, "green"),
	} {
		_, err := newApp(node, web("8100"), rpc, hs, label, &appRegistry{}, gate, bad)
		require.Error(t, err)
	}
}
