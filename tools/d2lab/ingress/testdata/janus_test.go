package room

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	ws "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	binding "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Capture the identity of the reply that actually crossed gRPC, per UID.
type observedStream struct {
	grpc.ClientStream
	replies *sync.Map
}

func (s observedStream) RecvMsg(v any) error {
	if err := s.ClientStream.RecvMsg(v); err != nil {
		return err
	}
	if r, ok := v.(*intra.TunnelResponse); ok && r.Obj == 72 && !r.Envelope.GetBind() {
		s.replies.Store(r.Envelope.Uid, proto.CloneOf(r.Envelope))
	}
	return nil
}

type ingress struct {
	name             string
	tcp, ws          gateway
	streams, sockets gateServer
	replies          sync.Map
}

func listener(t *testing.T, web bool, svc *service.Service) (string, gateServer) {
	t.Helper()
	cfg := netconf.Default()
	cfg.Worker.WorkerSize = 1
	cfg.WebSocket.AllowOrigins = []string{origin}
	opts := []server.Option{server.WithConf(cfg), server.WithLogger(slog.New(slog.DiscardHandler))}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	var s gateServer
	if web {
		s, err = ws.NewServer(addr, "/gate", svc, opts...)
	} else {
		s, err = tcp.NewServer(addr, svc, opts...)
	}
	require.NoError(t, err)
	run, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, s.Start(run))
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, s.Stop(ctx))
		select {
		case <-s.WaitStopped():
		case <-ctx.Done():
			t.Fatal("gateway stop timed out")
		}
		require.Empty(t, s.WIDList())
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err == nil {
			require.NoError(t, conn.Close())
			t.Fatal("listener still open")
		}
		require.NoError(t, ctx.Err())
		t.Logf("ingress ws=%t workers=0 listener closed", web)
	})
	return addr, s
}

func startIngress(t *testing.T, name string) *ingress {
	t.Helper()
	g := &ingress{name: name}
	raw, err := os.ReadFile("ready")
	require.NoError(t, err)
	var eps []endpoint
	require.NoError(t, json.Unmarshal(raw, &eps))
	require.Len(t, eps, 2)
	require.NotEqual(t, eps[0].Boot, eps[1].Boot)
	shard := 0
	if name == "B" {
		shard = 1
	}
	d := roomDiscovery{instances: []*registry.ServiceInstance{eps[0].instance(t, shard), eps[1].instance(t, 1-shard)}}
	f := &pathFaults{primary: eps[0].Addr}
	observe := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		s, err := open(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}
		return observedStream{s, &g.replies}, nil
	}
	conn := dialGatewayConn(t, d, grpc.WithChainStreamInterceptor(observe, f.intercept), grpc.WithContextDialer(f.dial))
	rt := &router.RouteTable{RouteTable: routetable.NewMasterRouteTable(nil, "pair", routetable.WithTTL(time.Hour))}
	svc := service.NewTCPService(slog.New(slog.DiscardHandler), &conf.Label{}, rt, nil, nil, NewClient(conn))
	c := credentials(t)
	g.tcp.cipher, g.ws.cipher, g.ws.ws = c, c, true
	g.tcp.addr, g.streams = listener(t, false, svc)
	g.ws.addr, g.sockets = listener(t, true, svc)
	return g
}

func notify(t *testing.T, name string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	root, err := os.OpenRoot(".")
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, root.WriteFile(name+".tmp", data, 0600))
	require.NoError(t, root.Rename(name+".tmp", name))
}

func await(t *testing.T, name string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(name); return err == nil }, 12*time.Second, 5*time.Millisecond, "waiting for %s", name)
}

func (g *ingress) report(p *peer, stage string, uid int64) {
	t := p.t
	t.Helper()
	g.replies.Delete(uid)
	r := p.detail()
	require.EqualValues(t, 4, r.Basic.RoomType)
	require.Len(t, r.Members, 2)
	require.Equal(t, "82", r.Members[82].GetUser().GetId())
	require.Empty(t, r.Requests)
	if stage == "initial" || uid != 17 {
		require.Empty(t, r.Invitees)
	} else {
		require.Equal(t, []int64{91}, r.Invitees)
	}
	v, ok := g.replies.Load(uid)
	require.True(t, ok)
	e := v.(*binding.Envelope)
	require.NotEmpty(t, e.CommandId)
	notify(t, stage+"-"+g.name+"-"+strconv.FormatInt(uid, 10), e)
}

func (g *ingress) drain(t *testing.T, name string, wsCount int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(g.streams.WIDList()) == 0 && len(g.sockets.WIDList()) == wsCount
	}, 4*time.Second, 10*time.Millisecond)
	t.Logf("ingress %s TCP=0 WS=%d", name, len(g.sockets.WIDList()))
	notify(t, name, true)
}

func (g *ingress) original(t *testing.T) {
	t.Helper()
	require.True(t, t.Run("retainedWS", func(t *testing.T) {
		guest := g.ws.login(t, 82, 2)
		require.True(t, t.Run("initial", func(t *testing.T) {
			parent := guest.t
			guest.t = t
			defer func() { guest.t = parent }()
			owner := g.tcp.login(t, 17, 1)
			owner.call(72, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, new(msg.SCCreateRoom))
			join(owner, guest)
			g.report(owner, "initial", 17)
			g.report(guest, "initial", 82)
			await(t, "initial-ok")
		}))
		g.drain(t, "move", 1)
		await(t, "canary-B-17")
		g.report(guest, "canary", 82)
		await(t, "abort")
		require.True(t, t.Run("rollback", func(t *testing.T) {
			parent := guest.t
			guest.t = t
			defer func() { guest.t = parent }()
			owner := g.tcp.login(t, 17, 4)
			g.report(owner, "rollback", 17)
			g.report(guest, "rollback", 82)
			await(t, "rollback-ok")
		}))
		g.drain(t, "retry", 1)
		await(t, "retry-B-17")
		g.report(guest, "retry", 82)
		await(t, "retry-ok")
	}))
	g.drain(t, "full", 0)
}

func (g *ingress) replacement(t *testing.T) {
	t.Helper()
	await(t, "move")
	require.True(t, t.Run("canary", func(t *testing.T) {
		owner := g.tcp.login(t, 17, 3)
		require.Empty(t, owner.detail().Invitees)
		owner.call(72, seq.RoomSeq_InviteToJoinRoom, &msg.CSInviteToJoinRoom{UserId: 91}, new(msg.SCInviteToJoinRoom))
		g.report(owner, "canary", 17)
		await(t, "canary-ok")
	}))
	g.drain(t, "abort", 0)
	await(t, "retry")
	require.True(t, t.Run("complete", func(t *testing.T) {
		owner := g.tcp.login(t, 17, 5)
		g.report(owner, "retry", 17)
		await(t, "full")
		guest := g.ws.login(t, 82, 6)
		g.report(guest, "complete", 82)
		g.report(owner, "complete", 17)
		await(t, "complete-ok")
	}))
	g.drain(t, "done", 0)
}

func TestIngressGate(t *testing.T) {
	t.Parallel()
	name := os.Getenv("INGRESS_NODE")
	require.Contains(t, []string{"A", "B"}, name)
	g := startIngress(t, name)
	if name == "A" {
		g.original(t)
	} else {
		g.replacement(t)
	}
}
