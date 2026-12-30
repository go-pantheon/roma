package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

type shutdownNode struct{ retired atomic.Bool }

func (n *shutdownNode) Valid() bool                                 { return !n.retired.Load() }
func (n *shutdownNode) Retire()                                     { n.retired.Store(true) }
func (*shutdownNode) BootID() string                                { return "test" }
func (n *shutdownNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type shutdownRegistry struct {
	ready    chan struct{}
	failure  error
	attempts atomic.Int32
	drains   *atomic.Int32
}

func (r *shutdownRegistry) Register(context.Context, *registry.ServiceInstance) error {
	close(r.ready)
	return nil
}
func (r *shutdownRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	if r.drains.Load() != 1 {
		return errors.New("expected one drain before deregistration")
	}
	r.attempts.Add(1)
	return r.failure
}

type shutdownPlayer struct {
	failure error
	saves   atomic.Int32
}

func (*shutdownPlayer) ID() int64   { return 17 }
func (*shutdownPlayer) Valid() bool { return true }
func (*shutdownPlayer) Token() ownership.Token {
	return ownership.Token{Epoch: 1, BootID: "test", ActivationID: "a"}
}
func (*shutdownPlayer) UnsafeObject() any             { return nil }
func (p *shutdownPlayer) Save(context.Context) error  { p.saves.Add(1); return p.failure }
func (*shutdownPlayer) Release(context.Context) error { return nil }

func TestKratosShutdown(t *testing.T) {
	t.Parallel()
	failure := errors.New("final player save failed")
	checkShutdown(t, failure, false)
	checkShutdown(t, failure, true)
	checkShutdown(t, nil, false)
}

func checkShutdown(t *testing.T, want error, retire bool) {
	t.Helper()
	node := new(shutdownNode)
	store := &shutdownPlayer{failure: want}
	manager, cleanup := life.NewManager(slog.Default(), node, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) { return store, false, nil })
	defer func() { require.ErrorIs(t, cleanup(), want) }()
	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5")
	session, err := manager.Connect(ctx, 17, nil)
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error { c.Changed(); return nil }))
	reg := &shutdownRegistry{ready: make(chan struct{}), drains: &store.saves}
	web := func() *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
	gate := admission.New(node)
	healthServer := &health.Server{Server: web()}
	app, err := newApp(web(), rpc, healthServer, &conf.Label{Service: "player"}, reg, node, &core.Manager{Manager: manager}, gate, startup.ServerID(startup.DefaultServerID))
	require.NoError(t, err)
	require.Equal(t, node.BootID(), app.ID())
	checkReady := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		healthServer.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/readyz", nil))
		require.Equal(t, want, w.Code)
		require.Empty(t, w.Body.String())
	}
	checkReady(503)
	result := make(chan error, 1)
	go func() { result <- app.Run() }()
	select {
	case <-reg.ready:
	case err := <-result:
		t.Fatalf("Run ended before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	checkReady(200)
	require.Equal(t, "drained", gate.BeginDrain().State)
	checkReady(503)
	require.Zero(t, reg.drains.Load())
	require.True(t, node.Valid())
	if retire {
		reg.failure = errors.New("registry unavailable")
		node.Retire()
	} else {
		require.NoError(t, app.Stop())
	}
	select {
	case err := <-result:
		require.EqualValues(t, 1, reg.attempts.Load())
		if retire {
			require.ErrorIs(t, err, reg.failure)
			require.ErrorIs(t, err, ownership.ErrFenced)
		}
		require.EqualValues(t, 1, store.saves.Load())
		require.ErrorIs(t, err, want)
		report := manager.DrainReport()
		require.True(t, report.Complete)
		require.Zero(t, report.Pending)
		require.Zero(t, report.Unknown)
		require.ErrorIs(t, report.First, want)
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown timed out")
	}
}
