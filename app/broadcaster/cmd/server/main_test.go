package main

import (
	"context"
	"errors"
	"flag"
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
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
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
	if flag.NArg() == 2 && flag.Arg(0) == "invalid-config" {
		os.Args = []string{os.Args[0], "-conf", flag.Arg(1)}
		main()
		return
	}
	t.Parallel()
	binary, err := os.Executable()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("password: hidden-marker\nbroken: ["), 0600))
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestInvalidConfigurationExit$", "--", "invalid-config", path) // #nosec G204 -- Re-exec this test binary with a private fixture.
	cmd.Env = []string{"PANTHEON_SCHEMA_MODE=verify"}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode())
	require.NotContains(t, string(out), "hidden-marker")
	require.NotContains(t, string(out), "panic")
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
			app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate)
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
	app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate)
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
	app, err := newApp(node, web("8100"), rpc, hs, label, reg, gate)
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
