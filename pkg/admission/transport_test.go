package admission

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/http/health"
	player "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	room "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestHealthAndInFlight(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	h := health.NewServer("127.0.0.1:0")
	h.HandleFunc("/readyz", g.ReadyHTTP)
	read := func(path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, want, w.Code)
		require.Empty(t, w.Body.String())
	}
	read("/health", 200)
	read("/readyz", 503)
	g.refresh(true, time.Now())
	read("/readyz", 200)
	started, finish := make(chan struct{}), make(chan struct{})
	work := g.HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		w.WriteHeader(http.StatusAccepted)
	}))
	call := func() int {
		w := httptest.NewRecorder()
		work.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		return w.Code
	}
	result := make(chan int, 1)
	go func() { result <- call() }()
	<-started
	state := g.BeginDrain()
	close(finish)
	require.Equal(t, "draining", state.State)
	require.Equal(t, 1, state.Inflight)
	require.Equal(t, http.StatusAccepted, <-result)
	require.Equal(t, 503, call())
	require.Equal(t, "drained", g.Status().State)
	read("/health", 200)
	read("/readyz", 503)
}

type fakeStream struct {
	grpc.ServerStream
	ctx     context.Context
	recv    func()
	trailer metadata.MD
}

func (s *fakeStream) Context() context.Context  { return s.ctx }
func (s *fakeStream) RecvMsg(any) error         { s.recv(); return nil }
func (s *fakeStream) SetTrailer(md metadata.MD) { s.trailer = metadata.Join(s.trailer, md) }

func TestTunnelBoundary(t *testing.T) {
	t.Parallel()
	for _, method := range []string{room.TunnelService_Tunnel_FullMethodName, player.TunnelService_Tunnel_FullMethodName} {
		info := &grpc.StreamServerInfo{FullMethod: method}
		g := New(new(testNode))
		ss := &fakeStream{ctx: t.Context(), recv: func() {}}
		unexpected := func(any, grpc.ServerStream) error { t.Fatal("unqualified stream reached handler"); return nil }
		require.Equal(t, codes.Unavailable, status.Code(g.Stream(nil, ss, info, unexpected)))
		g.refresh(true, time.Now())
		err := g.Stream(nil, ss, info, func(_ any, s grpc.ServerStream) error {
			require.NoError(t, s.RecvMsg(nil))
			require.Equal(t, Status{ID: "boot", State: "ready", Connections: 1, Inflight: 1}, g.Status())
			ss.recv = func() {
				require.Equal(t, Status{ID: "boot", State: "draining", Connections: 1}, g.BeginDrain())
			}
			return s.RecvMsg(nil)
		})
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, "drained", g.Status().State)
		require.Equal(t, codes.Unavailable, status.Code(g.Stream(nil, ss, info, unexpected)))
		require.Empty(t, ss.trailer)
		ss.ctx = metadata.NewIncomingContext(t.Context(), metadata.Pairs("pantheon-probe", "nonce"))
		require.NoError(t, g.Stream(nil, ss, info, func(_ any, stream grpc.ServerStream) error {
			require.Same(t, ss, stream)
			require.Zero(t, g.Status().Connections)
			return nil
		}))
		require.Equal(t, []string{"closed"}, ss.trailer.Get("pantheon-admission"))
	}
}

func TestDrainDuringProbe(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	g.refresh(true, time.Now())
	ss := &fakeStream{ctx: metadata.NewIncomingContext(t.Context(), metadata.Pairs("pantheon-probe", "nonce"))}
	info := &grpc.StreamServerInfo{FullMethod: room.TunnelService_Tunnel_FullMethodName}
	err := g.Stream(nil, ss, info, func(any, grpc.ServerStream) error {
		require.True(t, g.Ready())
		g.BeginDrain()
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"closed"}, ss.trailer.Get("pantheon-admission"))
}

func TestDrainVersusRefresh(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	checking, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		g.Refresh(t.Context(), func(context.Context) error {
			close(checking)
			<-resume
			return nil
		})
	}()
	<-checking
	g.BeginDrain()
	close(resume)
	<-done
	require.Equal(t, "drained", g.Status().State)
	require.False(t, g.enter())
}

func TestRecvMsgDrainRejectVsNormalCloseZeroReject(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	var rejects atomic.Int32
	g.SetOnReject(func(time.Duration) { rejects.Add(1) })
	g.refresh(true, time.Now())

	// 1. Normal stream close (s.closed == true): RecvMsg MUST NOT fire onReject.
	ss := &fakeStream{ctx: t.Context(), recv: func() {}}
	tun := &tunnel{ServerStream: ss, gate: g}
	g.mu.Lock()
	g.status.Connections = 1
	g.mu.Unlock()
	tun.close()
	err := tun.RecvMsg(nil)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.True(t, IsAdmissionClosed(err))
	require.False(t, IsAdmissionRejected(err))
	require.Zero(t, rejects.Load())

	// 2. Active stream during drain (!s.closed && state != "ready"): RecvMsg fires onReject EXACTLY once.
	g2 := New(new(testNode))
	var rejects2 atomic.Int32
	g2.SetOnReject(func(time.Duration) { rejects2.Add(1) })
	g2.refresh(true, time.Now())
	ss2 := &fakeStream{ctx: t.Context(), recv: func() { g2.BeginDrain() }}
	tun2 := &tunnel{ServerStream: ss2, gate: g2}
	g2.mu.Lock()
	g2.status.Connections = 1
	g2.mu.Unlock()
	err2 := tun2.RecvMsg(nil)
	require.Equal(t, codes.Unavailable, status.Code(err2))
	require.True(t, IsAdmissionRejected(err2))
	require.False(t, IsAdmissionClosed(err2))
	require.Equal(t, int32(1), rejects2.Load())
	tun2.close()
}
