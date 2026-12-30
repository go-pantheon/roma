package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	broadcasterclient "github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type publishedEvent struct {
	topic string
	msg   *v1.PushMessage
}

type sharedRedisHook struct {
	mu        sync.Mutex
	routes    map[string]string
	published []publishedEvent
}

func (h *sharedRedisHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, stubRedisErr("unexpected dial")
	}
}

func (h *sharedRedisHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch c := cmd.(type) {
		case *redis.StringCmd:
			if len(c.Args()) < 2 {
				c.SetErr(redis.Nil)
				return redis.Nil
			}
			key, _ := c.Args()[1].(string)
			val, ok := h.routes[key]
			if !ok {
				c.SetErr(redis.Nil)
				return redis.Nil
			}
			c.SetVal(val)
			return nil
		case *redis.SliceCmd:
			args := c.Args()[1:]
			vals := make([]any, len(args))
			for i, raw := range args {
				key, _ := raw.(string)
				if val, ok := h.routes[key]; ok {
					vals[i] = val
				}
			}
			c.SetVal(vals)
			return nil
		default:
			return nil
		}
	}
}

func (h *sharedRedisHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, cmd := range cmds {
			intCmd, ok := cmd.(*redis.IntCmd)
			if !ok {
				continue
			}
			args := intCmd.Args()
			if len(args) == 3 {
				topic, _ := args[1].(string)
				var raw []byte
				switch v := args[2].(type) {
				case []byte:
					raw = v
				case string:
					raw = []byte(v)
				}
				msg := &v1.PushMessage{}
				if err := proto.Unmarshal(raw, msg); err == nil {
					h.published = append(h.published, publishedEvent{topic: topic, msg: msg})
				}
			}
			intCmd.SetVal(1)
		}
		return nil
	}
}

func (h *sharedRedisHook) snapshotPublished() []publishedEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]publishedEvent, len(h.published))
	copy(out, h.published)
	return out
}

type staticBroadcasterDiscovery struct {
	instances []*registry.ServiceInstance
}

func (d staticBroadcasterDiscovery) GetService(_ context.Context, name string) ([]*registry.ServiceInstance, error) {
	if name != ServiceName {
		return nil, fmt.Errorf("unexpected discovery target %q", name)
	}
	return d.instances, nil
}

func (d staticBroadcasterDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	return &staticBroadcasterWatcher{ctx: ctx, initial: instances}, nil
}

type staticBroadcasterWatcher struct {
	ctx     context.Context
	initial []*registry.ServiceInstance
}

func (w *staticBroadcasterWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.initial != nil {
		instances := w.initial
		w.initial = nil
		return instances, nil
	}
	<-w.ctx.Done()
	return nil, w.ctx.Err()
}

func (*staticBroadcasterWatcher) Stop() error { return nil }

type capturingJanusGate struct {
	gatev1.UnimplementedPushServiceServer
	mu         sync.Mutex
	calls      int
	lastColor  string
	lastSID    string
	pushed     bool
	trailer    metadata.MD
	returnCode error
}

func (g *capturingJanusGate) Push(ctx context.Context, _ *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	g.mu.Lock()
	g.calls++
	if vals := md.Get(downlink.HeaderColor); len(vals) == 1 {
		g.lastColor = vals[0]
	}
	if vals := md.Get(downlink.HeaderSID); len(vals) == 1 {
		g.lastSID = vals[0]
	}
	pushed := g.pushed
	trailer := g.trailer.Copy()
	err := g.returnCode
	g.mu.Unlock()
	if trailer != nil {
		_ = grpc.SetTrailer(ctx, trailer)
	}
	if err != nil {
		return nil, err
	}
	return &gatev1.PushResponse{Pushed: pushed}, nil
}

type broadcasterHarness struct {
	httpHost string
	grpcHost string
	gate     *admission.Gate
	httpBuf  *syncBuffer
	grpcBuf  *syncBuffer
	instance *registry.ServiceInstance
}

func startBroadcasterHarness(t *testing.T, rdb redis.UniversalClient, scope core.Scope, gates []string) *broadcasterHarness {
	t.Helper()
	ctx := t.Context()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))

	rt, stopRT, err := core.NewRouteTableManagerWithScope(rdb, scope)
	require.NoError(t, err)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)

	var dispatcher *data.GateDispatcher
	if len(gates) > 0 {
		var closeDisp func()
		dispatcher, closeDisp, err = data.NewGateDispatcher(gates)
		require.NoError(t, err)
		t.Cleanup(closeDisp)
	}

	dom := domain.NewPubDomain(ps, rt, dispatcher, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)
	svc := service.NewBroadcasterService(uc, discard)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	httpBuf := &syncBuffer{}
	grpcBuf := &syncBuffer{}
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}
	hs := NewHTTPServerWithScope(cfg, slog.New(slog.NewJSONHandler(httpBuf, nil)), svc, gate, callers, scope)
	gs := NewGRPCServerWithScope(cfg, slog.New(slog.NewJSONHandler(grpcBuf, nil)), svc, gate, callers, scope)

	httpURL, err := hs.Endpoint()
	require.NoError(t, err)
	grpcURL, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 2)
	go func() { done <- hs.Start(ctx) }()
	go func() { done <- gs.Start(ctx) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, hs.Stop(stopCtx))
		require.NoError(t, gs.Stop(stopCtx))
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	})

	md := map[string]string{
		profile.ServiceKey: ServiceName,
		profile.ColorKey:   scope.Color,
	}
	id := "single"
	if scope.MultiSID {
		md[broadcasterclient.MetadataSIDKey] = scope.SID.String()
		id = "sid-" + scope.SID.String()
	}
	return &broadcasterHarness{
		httpHost: httpURL.Host,
		grpcHost: grpcURL.Host,
		gate:     gate,
		httpBuf:  httpBuf,
		grpcBuf:  grpcBuf,
		instance: &registry.ServiceInstance{
			ID:        id,
			Name:      ServiceName,
			Metadata:  md,
			Endpoints: []string{"grpc://" + grpcURL.Host},
		},
	}
}

func startCapturingJanusGate(t *testing.T, pushed bool, trailer metadata.MD) (string, *capturingJanusGate) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	g := &capturingJanusGate{pushed: pushed, trailer: trailer}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, g)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis.Addr().String(), g
}

const broadcasterReadyProbeMethod = "/pantheon.broadcaster.internal.ReadinessProbe/Ping"

func waitBroadcasterPickerReady(t *testing.T, conn *broadcasterclient.Conn, color string, sid int64, multiSID bool) {
	t.Helper()
	deadlineCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	probeCtx := xcontext.AppendToServerContext(deadlineCtx, xcontext.CtxColor, color)
	if multiSID {
		probeCtx = metadata.AppendToOutgoingContext(probeCtx, BroadcasterSIDHeader, strconv.FormatInt(sid, 10))
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		callCtx, callCancel := context.WithTimeout(probeCtx, 200*time.Millisecond)
		err := conn.Invoke(callCtx, broadcasterReadyProbeMethod, &v1.PushResponse{}, &v1.PushResponse{})
		callCancel()
		if status.Code(err) == codes.Unimplemented {
			return
		}
		lastErr = err
		select {
		case <-deadlineCtx.Done():
			t.Fatalf("picker did not become ready for color=%q sid=%d multiSID=%v: %v", color, sid, multiSID, lastErr)
		case <-ticker.C:
		}
	}
}

func TestMultiSIDBroadcasterRoutingAndIsolation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Shared Redis route table with same color + same UID online on SID 1 and SID 7 at different gates.
	hook := &sharedRedisHook{
		routes: map[string]string{
			routetable.Key("janus.gate.interface.sid.1", "blue", 17): "gate-s1-a",
			routetable.Key("janus.gate.interface.sid.1", "blue", 18): "gate-s1-a",
			routetable.Key("janus.gate.interface.sid.7", "blue", 17): "gate-s7-b",
			routetable.Key("janus.gate.interface.sid.7", "blue", 18): "gate-s7-c",
			routetable.Key("janus.gate.interface", "blue", 17):       "gate-single",
		},
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	gateAddr1, janus1 := startCapturingJanusGate(t, true, metadata.Pairs(downlink.TrailerQueued, "2", downlink.TrailerFailed, "0"))
	gateAddr2, janus2 := startCapturingJanusGate(t, false, metadata.Pairs(downlink.TrailerQueued, "0", downlink.TrailerFailed, "0"))

	b1 := startBroadcasterHarness(t, rdb, core.MultiSIDScope(1, "blue"), nil)
	b7 := startBroadcasterHarness(t, rdb, core.MultiSIDScope(7, "blue"), []string{gateAddr1, gateAddr2})
	bSingle := startBroadcasterHarness(t, rdb, core.Scope{MultiSID: false, SID: 7, Color: "blue"}, nil)

	disc := staticBroadcasterDiscovery{instances: []*registry.ServiceInstance{b1.instance, b7.instance, bSingle.instance}}
	conn, err := broadcasterclient.NewConnWithMode(slog.New(slog.DiscardHandler), nil, disc, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	waitBroadcasterPickerReady(t, conn, "blue", 1, true)
	waitBroadcasterPickerReady(t, conn, "blue", 7, true)
	pub := broadcasterclient.NewPublisher(conn)

	baseCtx := xcontext.AppendToServerContext(ctx, xcontext.CtxColor, "blue", xcontext.CtxSID, "42")
	bodies := []*v1.PushBody{{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: []byte("public-notice"),
	}}

	// Push + Multicast to SID 1 -> hits Broadcaster 1 -> reads .sid.1 -> publishes only to gate-s1-a.
	require.NoError(t, pub.Push(broadcasterclient.WithTargetSID(baseCtx, 1), 17, bodies))
	rep1, err := pub.MulticastWithReport(broadcasterclient.WithTargetSID(baseCtx, 1), []int64{17, 18}, bodies)
	require.NoError(t, err)
	require.Equal(t, multicast.Report{Confirmed: 1}, rep1)

	// Push + Multicast to SID 7 -> hits Broadcaster 7 -> reads .sid.7 -> publishes only to gate-s7-b / gate-s7-c.
	require.NoError(t, pub.Push(broadcasterclient.WithTargetSID(baseCtx, 7), 17, bodies))
	rep7, err := pub.MulticastWithReport(broadcasterclient.WithTargetSID(baseCtx, 7), []int64{17, 18}, bodies)
	require.NoError(t, err)
	require.Equal(t, multicast.Report{Confirmed: 2}, rep7)

	events := hook.snapshotPublished()
	require.Len(t, events, 5)
	require.Equal(t, "gate-s1-a", events[0].topic)
	require.Equal(t, []int64{17}, events[0].msg.GetUids())
	require.Equal(t, "gate-s1-a", events[1].topic)
	require.Equal(t, []int64{17, 18}, events[1].msg.GetUids())
	require.Equal(t, "gate-s7-b", events[2].topic)
	require.Equal(t, []int64{17}, events[2].msg.GetUids())
	topics7 := []string{events[3].topic, events[4].topic}
	require.ElementsMatch(t, []string{"gate-s7-b", "gate-s7-c"}, topics7)
	require.Empty(t, bSingle.grpcBuf.String())

	// Direct-gate Broadcast to Broadcaster 7 with announcement target SID 42 (distinct from routing SID 7).
	dlReport, err := pub.BroadcastWithReport(broadcasterclient.WithTargetSID(baseCtx, 7), bodies)
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusEmpty}, dlReport.Results)
	require.Equal(t, 1, janus1.calls)
	require.Equal(t, "blue", janus1.lastColor)
	require.Equal(t, "42", janus1.lastSID)
	require.Equal(t, 1, janus2.calls)
	require.Equal(t, "blue", janus2.lastColor)
	require.Equal(t, "42", janus2.lastSID)
	require.Len(t, hook.snapshotPublished(), 5)

	// Negative case: only wrong server (SID 7) and single-server are READY -> targeting SID 1 must reject with zero misdelivery.
	wrongOnlyConn, err := broadcasterclient.NewConnWithMode(
		slog.New(slog.DiscardHandler), nil,
		staticBroadcasterDiscovery{instances: []*registry.ServiceInstance{b7.instance, bSingle.instance}},
		true,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, wrongOnlyConn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	waitBroadcasterPickerReady(t, wrongOnlyConn, "blue", 7, true)
	require.Error(t, broadcasterclient.NewPublisher(wrongOnlyConn).Push(broadcasterclient.WithTargetSID(baseCtx, 1), 17, bodies))
	require.Len(t, hook.snapshotPublished(), 5)
	require.Empty(t, bSingle.grpcBuf.String())
}

func TestMultiSIDBroadcasterRejectsInvalidAndWrongDomain(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hook := &sharedRedisHook{
		routes: map[string]string{
			routetable.Key("janus.gate.interface.sid.7", "blue", 17): "gate-s7",
		},
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	b7 := startBroadcasterHarness(t, rdb, core.MultiSIDScope(7, "blue"), nil)

	cc, err := grpc.NewClient("passthrough:///"+b7.grpcHost,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	rpc := v1.NewPushServiceClient(cc)

	validBodies := []*v1.PushBody{{Data: []byte("notice")}}
	cases := []struct {
		name  string
		md    metadata.MD
		color string
	}{
		{
			name:  "missing_broadcaster_sid_even_with_global_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", xcontext.CtxSID, "7"),
			color: "blue",
		},
		{
			name:  "wrong_broadcaster_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", xcontext.CtxSID, "7", BroadcasterSIDHeader, "1"),
			color: "blue",
		},
		{
			name:  "duplicate_identical_broadcaster_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "7"),
			color: "blue",
		},
		{
			name:  "duplicate_conflicting_broadcaster_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "1"),
			color: "blue",
		},
		{
			name:  "noncanonical_leading_zero_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "07"),
			color: "blue",
		},
		{
			name:  "noncanonical_zero_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "0"),
			color: "blue",
		},
		{
			name:  "noncanonical_negative_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "-7"),
			color: "blue",
		},
		{
			name:  "noncanonical_plus_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "+7"),
			color: "blue",
		},
		{
			name:  "noncanonical_whitespace_sid",
			md:    metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, " 7"),
			color: "blue",
		},
		{
			name:  "missing_color_metadata",
			md:    metadata.Pairs(BroadcasterSIDHeader, "7"),
			color: "blue",
		},
		{
			name:  "duplicate_color_metadata",
			md:    metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue", xcontext.CtxColor, "blue"),
			color: "blue",
		},
		{
			name:  "wrong_color_metadata",
			md:    metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "green"),
			color: "green",
		},
		{
			name:  "body_color_mismatch",
			md:    metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue"),
			color: "green",
		},
		{
			name:  "body_color_empty",
			md:    metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue"),
			color: "",
		},
	}

	for _, tc := range cases {
		callCtx := metadata.NewOutgoingContext(ctx, tc.md)
		_, err := rpc.Push(callCtx, &v1.PushRequest{Uid: 17, Color: tc.color, Bodies: validBodies})
		require.Equal(t, codes.PermissionDenied, status.Code(err), tc.name)
		_, err = rpc.Multicast(callCtx, &v1.MulticastRequest{Uids: []int64{17}, Color: tc.color, Bodies: validBodies})
		require.Equal(t, codes.PermissionDenied, status.Code(err), tc.name)
		_, err = rpc.Broadcast(callCtx, &v1.BroadcastRequest{Color: tc.color, Sid: 7, Bodies: validBodies})
		require.Equal(t, codes.PermissionDenied, status.Code(err), tc.name)
	}
	require.Empty(t, hook.snapshotPublished())
	require.Empty(t, b7.grpcBuf.String())

	// Valid multi-SID call succeeds after all rejections.
	okCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue"))
	_, err = rpc.Push(okCtx, &v1.PushRequest{Uid: 17, Color: "blue", Bodies: validBodies})
	require.NoError(t, err)
	require.Len(t, hook.snapshotPublished(), 1)

	// Invalid multi-SID server scope fails closed even with well-formed headers.
	for _, badScope := range []core.Scope{
		{MultiSID: true, SID: 0, Color: "blue"},
		{MultiSID: true, SID: 7, Color: ""},
	} {
		mw := multiSIDGuard(badScope)
		called := false
		handler := mw(func(context.Context, any) (any, error) {
			called = true
			return nil, nil
		})
		inCtx := metadata.NewIncomingContext(ctx, metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue"))
		_, err := handler(inCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.False(t, called)
	}
}

func TestMultiSIDBroadcasterDisablesHTTPBusinessWithoutAffectingHealth(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hook := &sharedRedisHook{
		routes: map[string]string{
			routetable.Key("janus.gate.interface.sid.7", "blue", 17): "gate-s7",
		},
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	b7 := startBroadcasterHarness(t, rdb, core.MultiSIDScope(7, "blue"), nil)

	httpClient := &http.Client{Transport: &http.Transport{}}
	defer httpClient.CloseIdleConnections()
	post := func(path, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+b7.httpHost+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}

	// All HTTP business endpoints are disabled in multi-SID mode with zero side effects and zero request logs.
	require.Equal(t, http.StatusNotImplemented, post("/push", `{"uid":17,"color":"blue"}`))
	require.Equal(t, http.StatusNotImplemented, post("/multicast", `{"uids":[17],"color":"blue"}`))
	require.Equal(t, http.StatusNotImplemented, post("/broadcast", `{"color":"blue","sid":7}`))
	require.Empty(t, hook.snapshotPublished())
	require.Empty(t, b7.httpBuf.String())

	// Health readiness handler remains unaffected.
	w := httptest.NewRecorder()
	b7.gate.ReadyHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, w.Code)

	// Drain precedence still returns 503 on both HTTP business and /readyz.
	b7.gate.BeginDrain()
	require.Equal(t, http.StatusServiceUnavailable, post("/push", `{"uid":17,"color":"blue"}`))
	w = httptest.NewRecorder()
	b7.gate.ReadyHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestSingleServerBroadcasterPreservesLegacyBehaviorWithExplicitSID7(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hook := &sharedRedisHook{
		routes: map[string]string{
			routetable.Key("janus.gate.interface", "blue", 17): "gate-legacy",
		},
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	// Explicit SID=7 with MultiSID=false keeps single-server directory, HTTP, and gRPC semantics.
	b := startBroadcasterHarness(t, rdb, core.Scope{MultiSID: false, SID: startup.ServerID(7), Color: "blue"}, nil)

	httpClient := &http.Client{Transport: &http.Transport{}}
	defer httpClient.CloseIdleConnections()
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/push", `{"uid":17,"color":"blue"}`},
		{"/multicast", `{"uids":[17],"color":"blue"}`},
		{"/broadcast", `{"color":"blue","sid":7}`},
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+b.httpHost+tc.path, strings.NewReader(tc.body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode, tc.path)
	}

	// gRPC without pantheon-broadcaster-sid and with legacy x-md-global-sid passthrough works unchanged.
	cc, err := grpc.NewClient("passthrough:///"+b.grpcHost, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	rpc := v1.NewPushServiceClient(cc)
	legacyCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(xcontext.CtxSID, "7", xcontext.CtxColor, "blue"))
	_, err = rpc.Push(legacyCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
	require.NoError(t, err)

	// Single-server gRPC server rejects multi-SID routing header pantheon-broadcaster-sid with zero side effects.
	for _, headerSID := range []string{"1", "7", "bad"} {
		badCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(BroadcasterSIDHeader, headerSID, xcontext.CtxColor, "blue"))
		_, err = rpc.Push(badCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}

	events := hook.snapshotPublished()
	require.Len(t, events, 4)
	require.Equal(t, "gate-legacy", events[0].topic)
	require.Equal(t, "gate-legacy", events[1].topic)
	require.Equal(t, "gate.broadcast.message", events[2].topic)
	require.Equal(t, "gate-legacy", events[3].topic)
}

func TestMultiSIDGuardAndHTTPRejectUnit(t *testing.T) {
	t.Parallel()
	guard := multiSIDGuard(core.MultiSIDScope(7, "blue"))
	var called int
	handler := guard(func(context.Context, any) (any, error) {
		called++
		return "ok", nil
	})

	// Valid multi-SID request with distinct announcement target SID (42) in BroadcastRequest and x-md-global-sid.
	okCtx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
		BroadcasterSIDHeader, "7",
		xcontext.CtxColor, "blue",
		xcontext.CtxSID, "42",
	))
	res, err := handler(okCtx, &v1.BroadcastRequest{Color: "blue", Sid: 42})
	require.NoError(t, err)
	require.Equal(t, "ok", res)
	require.Equal(t, 1, called)

	// Reject every malformed, missing, duplicate, conflicting, or cross-domain input with zero handler invocation.
	badCases := []struct {
		name string
		ctx  context.Context
		req  any
	}{
		{"no_metadata", t.Context(), &v1.PushRequest{Color: "blue"}},
		{"missing_broadcaster_sid_only_global", metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue", xcontext.CtxSID, "7")), &v1.PushRequest{Color: "blue"}},
		{"wrong_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "1", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"dup_same_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"dup_diff_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "1", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"leading_zero_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "07", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"zero_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "0", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"negative_sid", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "-7", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"kratos_server_sid_conflict", xcontext.AppendToServerContext(okCtx, BroadcasterSIDHeader, "1"), &v1.PushRequest{Color: "blue"}},
		{"missing_color", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7")), &v1.PushRequest{Color: "blue"}},
		{"dup_color", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "blue", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"}},
		{"wrong_color", metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7", xcontext.CtxColor, "green")), &v1.PushRequest{Color: "green"}},
		{"kratos_server_color_conflict", xcontext.AppendToServerContext(okCtx, xcontext.CtxColor, "green"), &v1.PushRequest{Color: "blue"}},
		{"body_color_mismatch", okCtx, &v1.MulticastRequest{Color: "green"}},
		{"body_color_empty", okCtx, &v1.BroadcastRequest{Color: "", Sid: 7}},
		{"nil_req", okCtx, nil},
		{"unknown_req_type", okCtx, struct{}{}},
	}
	for _, tc := range badCases {
		_, err := handler(tc.ctx, tc.req)
		require.Equal(t, codes.PermissionDenied, status.Code(err), tc.name)
	}
	require.Equal(t, 1, called)

	// HTTP multi-SID filter rejects all business paths with 501 and never invokes next handler.
	nextCalled := false
	h := rejectHTTPMultiSID(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		nextCalled = true
	}))
	for _, path := range []string{"/push", "/multicast", "/broadcast"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
		require.Equal(t, http.StatusNotImplemented, w.Code, path)
	}
	require.False(t, nextCalled)

	// Single-server gRPC guard rejects pantheon-broadcaster-sid while allowing legacy x-md-global-sid.
	singleCalls := 0
	singleHandler := singleServerGuard()(func(context.Context, any) (any, error) {
		singleCalls++
		return "ok", nil
	})
	res, err = singleHandler(metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxSID, "7", xcontext.CtxColor, "blue")), &v1.PushRequest{Color: "blue"})
	require.NoError(t, err)
	require.Equal(t, "ok", res)
	require.Equal(t, 1, singleCalls)

	for _, badCtx := range []context.Context{
		metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "7")),
		metadata.NewIncomingContext(t.Context(), metadata.Pairs(BroadcasterSIDHeader, "1", xcontext.CtxSID, "7")),
		xcontext.AppendToServerContext(t.Context(), BroadcasterSIDHeader, "7"),
	} {
		_, err = singleHandler(badCtx, &v1.PushRequest{Color: "blue"})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	require.Equal(t, 1, singleCalls)
}
