package main

import (
	"context"
	"errors"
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
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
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

type shutdownRooms struct {
	domain.Directory
	failure  error
	releases atomic.Int32
}

func (*shutdownRooms) Acquire(_ context.Context, id int64, _ bool) (ownership.Token, space.State, error) {
	return ownership.Token{Epoch: 1, BootID: "test", ActivationID: "a"}, space.State{ID: id}, nil
}
func (*shutdownRooms) Valid(ownership.Token) bool { return true }
func (r *shutdownRooms) Release(context.Context, int64, ownership.Token, int64) error {
	r.releases.Add(1)
	return r.failure
}

func TestKratosShutdown(t *testing.T) {
	t.Parallel()
	failure := errors.New("room release failed")
	checkShutdown(t, failure, false)
	checkShutdown(t, failure, true)
	checkShutdown(t, nil, false)
}

func checkShutdown(t *testing.T, want error, retire bool) {
	t.Helper()
	node := new(shutdownNode)
	store := &shutdownRooms{failure: want}
	rooms, cleanup := biz.NewRoomUseCase(store, node)
	defer cleanup()
	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxUID, "17", xcontext.CtxOID, "72")
	binding, err := rooms.Bind(ctx, false, true)
	require.NoError(t, err)
	defer binding.Close()
	reg := &shutdownRegistry{ready: make(chan struct{}), drains: &store.releases}
	web := func() *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
	gate := admission.New(node)
	healthServer := &health.Server{Server: web()}
	app, err := newApp(web(), rpc, healthServer, &conf.Label{Service: "room"}, reg, placement.Shard{Count: 1}, node, rooms, gate)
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
		cleanup()
		require.ErrorIs(t, rooms.DrainResult(), want)
		require.EqualValues(t, 1, store.releases.Load())
		require.ErrorIs(t, err, want)
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown timed out")
	}
}
