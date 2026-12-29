package main

import (
	"context"
	"errors"
	"maps"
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
	"github.com/go-pantheon/roma/app/room/internal/guild"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc/test/bufconn"
)

type shutdownNode struct{ retired atomic.Bool }

func (n *shutdownNode) Valid() bool                                 { return !n.retired.Load() }
func (n *shutdownNode) Retire()                                     { n.retired.Store(true) }
func (*shutdownNode) BootID() string                                { return "test" }
func (n *shutdownNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type shutdownRegistry struct {
	ready              chan struct{}
	failure            error
	attempts           atomic.Int32
	drains             *atomic.Int32
	guildDrains        *atomic.Int32
	expectGuildRelease bool
}

func (r *shutdownRegistry) Register(context.Context, *registry.ServiceInstance) error {
	close(r.ready)
	return nil
}
func (r *shutdownRegistry) Deregister(context.Context, *registry.ServiceInstance) error {
	if r.drains.Load() != 1 {
		return errors.New("expected one drain before deregistration")
	}
	if r.guildDrains != nil && r.expectGuildRelease && r.guildDrains.Load() != 1 {
		return errors.New("expected one guild drain before deregistration")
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

type shutdownGuilds struct {
	failure  error
	releases atomic.Int32
}

func (*shutdownGuilds) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if create == nil {
		return ownership.Token{}, nil, ownership.ErrMissing
	}
	doc := maps.Clone(create)
	if _, ok := doc["_id"]; !ok {
		doc["_id"] = id
	}
	if _, ok := doc["version"]; !ok {
		doc["version"] = int64(0)
	}
	raw, err := bson.Marshal(doc)
	if err != nil {
		return ownership.Token{}, nil, err
	}
	return ownership.Token{Epoch: 1, BootID: "test", ActivationID: "g"}, raw, nil
}
func (*shutdownGuilds) Valid(ownership.Token) bool { return true }
func (*shutdownGuilds) Save(context.Context, int64, ownership.Token, int64, bson.M) error {
	return nil
}
func (g *shutdownGuilds) Release(context.Context, int64, ownership.Token, int64) error {
	g.releases.Add(1)
	return g.failure
}

func TestKratosShutdown(t *testing.T) {
	t.Parallel()
	roomErr := errors.New("room release failed")
	guildErr := errors.New("guild release failed")
	checkShutdown(t, roomErr, nil, false, false)
	checkShutdown(t, roomErr, nil, false, true)
	checkShutdown(t, nil, nil, false, false)
	checkShutdown(t, nil, nil, true, false)
	checkShutdown(t, nil, guildErr, true, false)
	checkShutdown(t, roomErr, guildErr, true, false)
	checkShutdown(t, roomErr, guildErr, true, true)
}

func checkShutdown(t *testing.T, wantRoom, wantGuild error, withGuild, retire bool) {
	t.Helper()
	node := new(shutdownNode)
	store := &shutdownRooms{failure: wantRoom}
	rooms, cleanup := biz.NewRoomUseCase(store, node)
	defer cleanup()
	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxUID, "17", xcontext.CtxOID, "72")
	binding, err := rooms.Bind(ctx, false, true)
	require.NoError(t, err)
	defer binding.Close()

	var (
		guilds     *guild.Runtime
		guildStore *shutdownGuilds
	)
	if withGuild {
		guildStore = &shutdownGuilds{failure: wantGuild}
		guilds = guild.New(guildStore, node)
		defer func() { _ = guilds.DrainResult() }()
		gb, err := guilds.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		defer gb.Close()
	}

	reg := &shutdownRegistry{ready: make(chan struct{}), drains: &store.releases}
	if guildStore != nil {
		reg.guildDrains = &guildStore.releases
		reg.expectGuildRelease = !retire
	}
	web := func() *http.Server {
		return http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "localhost"}))
	}
	rpc := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "localhost"}))
	gate := admission.New(node)
	healthServer := &health.Server{Server: web()}
	app, err := newApp(web(), rpc, healthServer, &conf.Label{Service: "room"}, reg, placement.Shard{Count: 1}, node, rooms, guilds, gate)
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
	if guildStore != nil {
		require.Zero(t, guildStore.releases.Load())
	}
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
		require.ErrorIs(t, rooms.DrainResult(), wantRoom)
		require.EqualValues(t, 1, store.releases.Load())
		if wantRoom != nil {
			require.ErrorIs(t, err, wantRoom)
		}
		if guildStore != nil {
			if retire {
				require.ErrorIs(t, guilds.DrainResult(), ownership.ErrFenced)
				require.Zero(t, guildStore.releases.Load())
			} else {
				require.ErrorIs(t, guilds.DrainResult(), wantGuild)
				require.EqualValues(t, 1, guildStore.releases.Load())
				if wantGuild != nil {
					require.ErrorIs(t, err, wantGuild)
				}
			}
		}
		if wantRoom == nil && wantGuild == nil && !retire {
			require.NoError(t, err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("shutdown timed out")
	}
}
