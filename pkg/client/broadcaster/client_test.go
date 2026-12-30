package broadcaster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/selector"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type discovery struct {
	instance *registry.ServiceInstance
}

func (d discovery) GetService(_ context.Context, name string) ([]*registry.ServiceInstance, error) {
	if name != "roma.broadcaster.service" {
		return nil, fmt.Errorf("unexpected discovery target %q", name)
	}
	return []*registry.ServiceInstance{d.instance}, nil
}

func (d discovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	return &watcher{ctx: ctx, initial: instances}, nil
}

type watcher struct {
	ctx     context.Context
	initial []*registry.ServiceInstance
}

func (w *watcher) Next() ([]*registry.ServiceInstance, error) {
	if w.initial != nil {
		instances := w.initial
		w.initial = nil
		return instances, nil
	}
	<-w.ctx.Done()
	return nil, w.ctx.Err()
}

func (*watcher) Stop() error { return nil }

type receiver struct {
	v1.UnimplementedPushServiceServer
	t       *testing.T
	calls   atomic.Int32
	trailer metadata.MD
	err     error
}

func (r *receiver) check(ctx context.Context, color string, bodies []*v1.PushBody) {
	r.calls.Add(1)
	assert.Equal(r.t, "blue", color)
	assert.Equal(r.t, []string{"blue"}, metadata.ValueFromIncomingContext(ctx, xcontext.CtxColor))
	if assert.Len(r.t, bodies, 1) {
		assert.Equal(r.t, []byte("notice"), bodies[0].Data)
	}
}

func (r *receiver) Push(ctx context.Context, req *v1.PushRequest) (*v1.PushResponse, error) {
	r.check(ctx, req.Color, req.Bodies)
	assert.Equal(r.t, int64(17), req.Uid)
	return &v1.PushResponse{}, nil
}

func (r *receiver) Broadcast(ctx context.Context, req *v1.BroadcastRequest) (*v1.BroadcastResponse, error) {
	r.check(ctx, req.Color, req.Bodies)
	assert.Equal(r.t, int64(42), req.Sid)
	if r.trailer != nil {
		assert.NoError(r.t, grpc.SetTrailer(ctx, r.trailer))
	}
	return &v1.BroadcastResponse{}, r.err
}

func (r *receiver) Multicast(ctx context.Context, req *v1.MulticastRequest) (*v1.MulticastResponse, error) {
	r.check(ctx, req.Color, req.Bodies)
	assert.Equal(r.t, []int64{17, 18, 19, 20}, req.Uids)
	if r.trailer != nil {
		assert.NoError(r.t, grpc.SetTrailer(ctx, r.trailer))
	}
	return &v1.MulticastResponse{}, r.err
}

func (r *receiver) publisher() *Publisher {
	t := r.t
	t.Helper()
	var config net.ListenConfig
	lis, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(server, health.NewServer())
	v1.RegisterPushServiceServer(server, r)
	done := make(chan error, 1)
	go func() { done <- server.Serve(lis) }()
	t.Cleanup(func() {
		server.Stop()
		assert.NoError(t, <-done)
	})

	d := discovery{&registry.ServiceInstance{
		Name:      "roma.broadcaster.service",
		Metadata:  map[string]string{profile.ColorKey: "blue"},
		Endpoints: []string{"grpc://" + lis.Addr().String()},
	}}
	rt := NewGateRouteTable(nil)
	require.Equal(t, "r_janus.gate.interface_{blue}_{17}", rt.BuildKey("blue", 17))
	cc, err := NewConn(slog.New(slog.DiscardHandler), rt, d)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cc.ClientConnInterface.(*grpc.ClientConn).Close()) })
	return NewPublisher(cc)
}

func TestPublisherDiscoveryWithoutUID(t *testing.T) {
	t.Parallel()
	r := &receiver{t: t}
	p := r.publisher()
	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "42")
	green := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "green")
	bodies := []*v1.PushBody{{Data: []byte("notice")}}
	uids := []int64{17, 18, 19, 20}
	require.NoError(t, p.Push(ctx, 17, bodies))
	require.NoError(t, p.Broadcast(ctx, bodies))
	require.NoError(t, p.Multicast(ctx, uids, bodies))

	for _, invalid := range []context.Context{
		t.Context(),
		green,
		xcontext.AppendToClientContext(t.Context(), xcontext.CtxColor, "blue"),
		xcontext.AppendToClientContext(green, xcontext.CtxColor, "blue"),
		metadata.AppendToOutgoingContext(green, xcontext.CtxColor, "blue"),
	} {
		require.Error(t, p.Push(invalid, 17, bodies))
		require.Error(t, p.Broadcast(invalid, bodies))
		require.Error(t, p.Multicast(invalid, uids, bodies))
		got, err := p.MulticastWithReport(invalid, uids, bodies)
		require.ErrorIs(t, err, multicast.ErrUnavailable)
		require.Zero(t, got)
		gotBroadcast, err := p.BroadcastWithReport(invalid, bodies)
		require.ErrorIs(t, err, downlink.ErrUnavailable)
		require.Empty(t, gotBroadcast.Results)
	}
	require.EqualValues(t, 3, r.calls.Load())
}

func TestBroadcastWithReport(t *testing.T) {
	t.Parallel()
	failed := status.Error(codes.Internal, "direct gate broadcast incomplete")
	for _, tc := range []struct {
		name        string
		trailer     metadata.MD
		rpcErr      error
		want        []downlink.Status
		unavailable bool
	}{
		{
			name:    "queued and empty",
			trailer: metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued,empty"),
			want:    []downlink.Status{downlink.StatusQueued, downlink.StatusEmpty},
		},
		{
			name:    "partial unknown",
			trailer: metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued,unknown"),
			rpcErr:  failed,
			want:    []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown},
		},
		{
			name:    "rejected and failed",
			trailer: metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "rejected,failed"),
			rpcErr:  failed,
			want:    []downlink.Status{downlink.StatusRejected, downlink.StatusFailed},
		},
		{
			name:        "legacy no trailer ok",
			unavailable: true,
		},
		{
			name:        "legacy no trailer err",
			rpcErr:      failed,
			unavailable: true,
		},
		{
			name:        "malformed status",
			trailer:     metadata.Pairs(downlink.TrailerGates, "1", downlink.TrailerResults, "invalid"),
			rpcErr:      failed,
			unavailable: true,
		},
		{
			name:        "gate count mismatch",
			trailer:     metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued"),
			unavailable: true,
		},
		{
			name:        "false success",
			trailer:     metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued,unknown"),
			unavailable: true,
		},
		{
			name:        "false failure",
			trailer:     metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued,empty"),
			rpcErr:      failed,
			unavailable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &receiver{t: t, trailer: tc.trailer, err: tc.rpcErr}
			p := r.publisher()
			ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "42")
			got, err := p.BroadcastWithReport(ctx, []*v1.PushBody{{Data: []byte("notice")}})
			require.EqualValues(t, 1, r.calls.Load())
			require.Equal(t, tc.want, got.Results)
			require.Equal(t, tc.unavailable, errors.Is(err, downlink.ErrUnavailable))
			if tc.rpcErr != nil {
				require.ErrorIs(t, err, tc.rpcErr)
			} else if !tc.unavailable {
				require.NoError(t, err)
			}
		})
	}
}

func TestMulticastWithReport(t *testing.T) {
	t.Parallel()
	failed := status.Error(codes.Unavailable, "publish failed")
	for _, tc := range []struct {
		name        string
		trailer     metadata.MD
		rpcErr      error
		want        multicast.Report
		unavailable bool
	}{
		{"mixed", metadata.Pairs("roma-multicast-v1", "1,2,0,0"), nil, multicast.Report{Missing: 1, Confirmed: 2}, false},
		{"partial", metadata.Pairs("roma-multicast-v1", "1,1,1,1"), failed, multicast.Report{Missing: 1, Confirmed: 1, Rejected: 1, Unknown: 1}, false},
		{"all missing", metadata.Pairs("roma-multicast-v1", "4,0,0,0"), failed, multicast.Report{Missing: 4}, false},
		{"legacy", nil, nil, multicast.Report{}, true},
		{"legacy failure", nil, failed, multicast.Report{}, true},
		{"malformed", metadata.Pairs("roma-multicast-v1", "bad"), failed, multicast.Report{}, true},
		{"excess endpoints", metadata.Pairs("roma-multicast-v1", "1,4,0,0"), nil, multicast.Report{}, true},
		{"false success", metadata.Pairs("roma-multicast-v1", "0,1,0,1"), nil, multicast.Report{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &receiver{t: t, trailer: tc.trailer, err: tc.rpcErr}
			p := r.publisher()
			ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue")
			got, err := p.MulticastWithReport(ctx, []int64{17, 18, 19, 20}, []*v1.PushBody{{Data: []byte("notice")}})
			require.EqualValues(t, 1, r.calls.Load())
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.unavailable, errors.Is(err, multicast.ErrUnavailable))
			if tc.rpcErr != nil {
				require.ErrorIs(t, err, tc.rpcErr)
			} else if !tc.unavailable {
				require.NoError(t, err)
			}
		})
	}
}

type multiDiscovery struct {
	instances []*registry.ServiceInstance
}

func (d multiDiscovery) GetService(_ context.Context, name string) ([]*registry.ServiceInstance, error) {
	if name != serviceName {
		return nil, fmt.Errorf("unexpected discovery target %q", name)
	}
	return d.instances, nil
}

func (d multiDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	return &watcher{ctx: ctx, initial: instances}, nil
}

type recordingReceiver struct {
	v1.UnimplementedPushServiceServer
	calls          atomic.Int32
	lastColor      atomic.Value
	lastHeaderSID  atomic.Value
	lastGlobalSID  atomic.Value
	lastRequestSID atomic.Int64
}

func (r *recordingReceiver) record(ctx context.Context, color string, reqSID int64) {
	r.calls.Add(1)
	r.lastColor.Store(color)
	r.lastHeaderSID.Store(metadata.ValueFromIncomingContext(ctx, BroadcasterSIDHeader))
	r.lastGlobalSID.Store(metadata.ValueFromIncomingContext(ctx, xcontext.CtxSID))
	r.lastRequestSID.Store(reqSID)
}

func (r *recordingReceiver) Push(ctx context.Context, req *v1.PushRequest) (*v1.PushResponse, error) {
	r.record(ctx, req.GetColor(), 0)
	return &v1.PushResponse{}, nil
}

func (r *recordingReceiver) Multicast(ctx context.Context, req *v1.MulticastRequest) (*v1.MulticastResponse, error) {
	r.record(ctx, req.GetColor(), 0)
	_ = grpc.SetTrailer(ctx, metadata.Pairs("roma-multicast-v1", "0,1,0,0"))
	return &v1.MulticastResponse{}, nil
}

func (r *recordingReceiver) Broadcast(ctx context.Context, req *v1.BroadcastRequest) (*v1.BroadcastResponse, error) {
	r.record(ctx, req.GetColor(), req.GetSid())
	_ = grpc.SetTrailer(ctx, metadata.Pairs(downlink.TrailerGates, "1", downlink.TrailerResults, "queued"))
	return &v1.BroadcastResponse{}, nil
}

func startRecordingServer(t *testing.T, id string, md map[string]string) (*recordingReceiver, *registry.ServiceInstance) {
	t.Helper()
	var cfg net.ListenConfig
	lis, err := cfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rec := &recordingReceiver{}
	srv := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	v1.RegisterPushServiceServer(srv, rec)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		assert.NoError(t, <-done)
	})
	return rec, &registry.ServiceInstance{
		ID:        id,
		Name:      serviceName,
		Metadata:  md,
		Endpoints: []string{"grpc://" + lis.Addr().String()},
	}
}

func TestGateRouteTableMultiSIDAndSingleServer(t *testing.T) {
	t.Parallel()
	rtDefault := NewGateRouteTable(nil)
	require.Equal(t, "r_janus.gate.interface_{blue}_{17}", rtDefault.BuildKey("blue", 17))

	rtSingle1, err := NewGateRouteTableForServer(nil, startup.ServerID(1), false)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface_{blue}_{17}", rtSingle1.BuildKey("blue", 17))

	rtSingle7, err := NewGateRouteTableForServer(nil, startup.ServerID(7), false)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface_{blue}_{17}", rtSingle7.BuildKey("blue", 17))

	rtMulti1, err := NewGateRouteTableForServer(nil, startup.ServerID(1), true)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.1_{blue}_{17}", rtMulti1.BuildKey("blue", 17))

	rtMulti7, err := NewGateRouteTableForServer(nil, startup.ServerID(7), true)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{17}", rtMulti7.BuildKey("blue", 17))

	for _, badSID := range []startup.ServerID{0, -1} {
		for _, multi := range []bool{false, true} {
			_, err := NewGateRouteTableForServer(nil, badSID, multi)
			require.ErrorIs(t, err, startup.ErrInvalidServerID)
		}
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv and os.Unsetenv.
func TestGateRouteTableAndConnFromEnv(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "")
	require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
	t.Setenv(startup.EnvServerID, "7")

	rt, err := NewGateRouteTableFromEnv(nil)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface_{blue}_{17}", rt.BuildKey("blue", 17))

	conn, err := NewConnFromEnv(slog.New(slog.DiscardHandler), rt, multiDiscovery{})
	require.NoError(t, err)
	require.False(t, conn.multiSID)
	require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close())

	t.Setenv(startup.EnvMultiSID, "1")
	rt, err = NewGateRouteTableFromEnv(nil)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{17}", rt.BuildKey("blue", 17))

	conn, err = NewConnFromEnv(slog.New(slog.DiscardHandler), rt, multiDiscovery{})
	require.NoError(t, err)
	require.True(t, conn.multiSID)
	require.NoError(t, conn.ClientConnInterface.(*grpc.ClientConn).Close())

	for _, bad := range []string{"", "0", "true", " 1"} {
		t.Setenv(startup.EnvMultiSID, bad)
		_, err = NewGateRouteTableFromEnv(nil)
		require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
		_, err = NewConnFromEnv(slog.New(slog.DiscardHandler), rt, multiDiscovery{})
		require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	}
}

const readyProbeMethod = "/pantheon.broadcaster.internal.ReadinessProbe/Ping"

func waitPickerReady(t *testing.T, conn *Conn, sid int64, multiSID bool) {
	t.Helper()
	deadlineCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	probeCtx := xcontext.AppendToServerContext(deadlineCtx, xcontext.CtxColor, "blue")
	if multiSID {
		probeCtx = metadata.AppendToOutgoingContext(probeCtx, BroadcasterSIDHeader, strconv.FormatInt(sid, 10))
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		callCtx, callCancel := context.WithTimeout(probeCtx, 200*time.Millisecond)
		err := conn.Invoke(callCtx, readyProbeMethod, &v1.PushResponse{}, &v1.PushResponse{})
		callCancel()
		if status.Code(err) == codes.Unimplemented {
			return
		}
		lastErr = err
		select {
		case <-deadlineCtx.Done():
			t.Fatalf("picker did not become ready for sid=%d multiSID=%v: %v", sid, multiSID, lastErr)
		case <-ticker.C:
		}
	}
}

func TestMultiSIDDiscoveryAndDedicatedHeader(t *testing.T) {
	t.Parallel()
	blueSID1, inst1 := startRecordingServer(t, "blue-1", map[string]string{profile.ColorKey: "blue", MetadataSIDKey: "1"})
	blueSID7, inst7 := startRecordingServer(t, "blue-7", map[string]string{profile.ColorKey: "blue", MetadataSIDKey: "7"})
	greenSID7, instGreen7 := startRecordingServer(t, "green-7", map[string]string{profile.ColorKey: "green", MetadataSIDKey: "7"})
	blueSingle, instSingle := startRecordingServer(t, "blue-single", map[string]string{profile.ColorKey: "blue"})

	d := multiDiscovery{instances: []*registry.ServiceInstance{inst1, inst7, instGreen7, instSingle}}
	logger := slog.New(slog.DiscardHandler)

	multiConn, err := NewConnWithMode(logger, nil, d, true)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, multiConn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	multiPub := NewPublisher(multiConn)

	// Wait via zero-side-effect probe until target instances enter the Kratos picker.
	waitPickerReady(t, multiConn, 1, true)
	waitPickerReady(t, multiConn, 7, true)

	bodies := []*v1.PushBody{{Data: []byte("notice")}}
	// Announcement target SID (42) in xcontext.CtxSID is distinct from broadcaster routing SID (1 / 7).
	baseCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "42")

	require.NoError(t, multiPub.Push(WithTargetSID(baseCtx, 1), 17, bodies))
	require.EqualValues(t, 1, blueSID1.calls.Load())
	require.Equal(t, []string{"1"}, blueSID1.lastHeaderSID.Load())
	require.Equal(t, []string{"42"}, blueSID1.lastGlobalSID.Load())
	require.Zero(t, blueSID7.calls.Load())
	require.Zero(t, greenSID7.calls.Load())
	require.Zero(t, blueSingle.calls.Load())

	report, err := multiPub.BroadcastWithReport(WithTargetSID(baseCtx, 7), bodies)
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, report.Results)
	require.EqualValues(t, 1, blueSID7.calls.Load())
	require.Equal(t, []string{"7"}, blueSID7.lastHeaderSID.Load())
	require.Equal(t, []string{"42"}, blueSID7.lastGlobalSID.Load())
	require.EqualValues(t, 42, blueSID7.lastRequestSID.Load())
	require.EqualValues(t, 1, blueSID1.calls.Load())
	require.Zero(t, greenSID7.calls.Load())
	require.Zero(t, blueSingle.calls.Load())

	mcReport, err := multiPub.MulticastWithReport(WithTargetSID(baseCtx, 7), []int64{17}, bodies)
	require.NoError(t, err)
	require.Equal(t, multicast.Report{Confirmed: 1}, mcReport)
	require.EqualValues(t, 2, blueSID7.calls.Load())

	// Negative case: only wrong server (SID 7) and single-server are READY -> targeting SID 1 must fail with zero misdelivery.
	wrongOnlyConn, err := NewConnWithMode(logger, nil, multiDiscovery{instances: []*registry.ServiceInstance{inst7, instSingle}}, true)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, wrongOnlyConn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	waitPickerReady(t, wrongOnlyConn, 7, true)
	require.Error(t, NewPublisher(wrongOnlyConn).Push(WithTargetSID(baseCtx, 1), 17, bodies))
	require.EqualValues(t, 1, blueSID1.calls.Load())
	require.EqualValues(t, 2, blueSID7.calls.Load())
	require.Zero(t, blueSingle.calls.Load())

	// Negative cases: missing, non-positive, conflicting, pre-existing header, or unknown SID (must never fall back to single-server).
	for _, badCtx := range []context.Context{
		baseCtx, // missing WithTargetSID even though x-md-global-sid is set
		WithTargetSID(baseCtx, 0),
		WithTargetSID(baseCtx, -7),
		WithTargetSID(WithTargetSID(baseCtx, 1), 7),
		WithTargetSID(metadata.AppendToOutgoingContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(metadata.AppendToOutgoingContext(baseCtx, BroadcasterSIDHeader, "1", BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(xcontext.AppendToServerContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(xcontext.AppendToClientContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(baseCtx, 9), // SID 9 absent; must not downgrade to blueSingle
	} {
		require.Error(t, multiPub.Push(badCtx, 17, bodies))
		gotMC, err := multiPub.MulticastWithReport(badCtx, []int64{17}, bodies)
		require.ErrorIs(t, err, multicast.ErrUnavailable)
		require.Zero(t, gotMC)
		gotBC, err := multiPub.BroadcastWithReport(badCtx, bodies)
		require.ErrorIs(t, err, downlink.ErrUnavailable)
		require.Empty(t, gotBC.Results)
	}

	// Direct Conn.Invoke bypassing Publisher is still guarded by node filter.
	for _, rawCtx := range []context.Context{
		metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxColor, "blue"),
		metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxColor, "blue", BroadcasterSIDHeader, "07"),
		metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "7"),
	} {
		err := multiConn.Invoke(rawCtx, v1.PushService_Push_FullMethodName, &v1.PushRequest{Color: "blue", Uid: 17}, &v1.PushResponse{})
		require.Error(t, err)
	}
	require.EqualValues(t, 1, blueSID1.calls.Load())
	require.EqualValues(t, 2, blueSID7.calls.Load())
	require.Zero(t, greenSID7.calls.Load())
	require.Zero(t, blueSingle.calls.Load())

	// Single-server Conn selects ONLY the 6-key instance without pantheon.sid and never falls through to multi-SID instances.
	singleConn, err := NewConn(logger, nil, d)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, singleConn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	waitPickerReady(t, singleConn, 0, false)
	singlePub := NewPublisher(singleConn)

	require.NoError(t, singlePub.Broadcast(baseCtx, bodies))
	require.EqualValues(t, 1, blueSingle.calls.Load())
	require.Empty(t, blueSingle.lastHeaderSID.Load())
	require.Equal(t, []string{"42"}, blueSingle.lastGlobalSID.Load())
	require.EqualValues(t, 42, blueSingle.lastRequestSID.Load())

	// Single-server Publisher rejects WithTargetSID and any pre-existing pantheon-broadcaster-sid header.
	for _, badSingleCtx := range []context.Context{
		WithTargetSID(baseCtx, 1),
		metadata.AppendToOutgoingContext(baseCtx, BroadcasterSIDHeader, "1"),
		xcontext.AppendToServerContext(baseCtx, BroadcasterSIDHeader, "1"),
		xcontext.AppendToClientContext(baseCtx, BroadcasterSIDHeader, "1"),
	} {
		require.Error(t, singlePub.Push(badSingleCtx, 17, bodies))
	}
	require.EqualValues(t, 1, blueSingle.calls.Load())

	// Single-server Conn with ONLY multi-SID instances in discovery fails closed.
	multiOnlyConn, err := NewConn(logger, nil, multiDiscovery{instances: []*registry.ServiceInstance{inst1, inst7}})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, multiOnlyConn.ClientConnInterface.(*grpc.ClientConn).Close()) })
	require.Error(t, NewPublisher(multiOnlyConn).Push(baseCtx, 17, bodies))
	require.EqualValues(t, 1, blueSID1.calls.Load())
	require.EqualValues(t, 2, blueSID7.calls.Load())
}

type stubSelectorNode struct {
	selector.Node
	id string
	md map[string]string
}

func (n stubSelectorNode) Metadata() map[string]string { return n.md }

func TestNodeFilterAndPrepareCallUnit(t *testing.T) {
	t.Parallel()
	nodes := []selector.Node{
		stubSelectorNode{id: "blue-1", md: map[string]string{profile.ColorKey: "blue", MetadataSIDKey: "1"}},
		stubSelectorNode{id: "blue-7", md: map[string]string{profile.ColorKey: "blue", MetadataSIDKey: "7"}},
		stubSelectorNode{id: "green-7", md: map[string]string{profile.ColorKey: "green", MetadataSIDKey: "7"}},
		stubSelectorNode{id: "blue-single", md: map[string]string{profile.ColorKey: "blue"}},
		stubSelectorNode{id: "blue-noncanon", md: map[string]string{profile.ColorKey: "blue", MetadataSIDKey: "07"}},
	}

	multiFilter := newNodeFilter(true)
	singleFilter := newNodeFilter(false)

	got := multiFilter(metadata.NewOutgoingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7")), nodes)
	require.Len(t, got, 1)
	require.Equal(t, "blue-7", got[0].(stubSelectorNode).id)

	got = multiFilter(metadata.NewOutgoingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "1")), nodes)
	require.Len(t, got, 1)
	require.Equal(t, "blue-1", got[0].(stubSelectorNode).id)

	// Missing, duplicate, non-canonical, or absent SID must select zero nodes (never fall back to blue-single).
	for _, md := range []metadata.MD{
		metadata.Pairs(xcontext.CtxColor, "blue"),
		metadata.Pairs(xcontext.CtxColor, "blue", xcontext.CtxSID, "7"),
		metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "07"),
		metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "0"),
		metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "-7"),
		metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7", BroadcasterSIDHeader, "7"),
		metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "9"),
		metadata.Pairs(xcontext.CtxColor, "blue", xcontext.CtxColor, "blue", BroadcasterSIDHeader, "7"),
	} {
		require.Empty(t, multiFilter(metadata.NewOutgoingContext(t.Context(), md), nodes))
	}

	// Single-server filter selects ONLY the 6-key node without pantheon.sid and rejects any multi-SID header.
	got = singleFilter(metadata.NewOutgoingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue")), nodes)
	require.Len(t, got, 1)
	require.Equal(t, "blue-single", got[0].(stubSelectorNode).id)
	require.Empty(t, singleFilter(metadata.NewOutgoingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue", BroadcasterSIDHeader, "1")), nodes))
	require.Empty(t, singleFilter(metadata.NewOutgoingContext(t.Context(), metadata.Pairs(xcontext.CtxColor, "blue")), nodes[:3]))

	// Publisher.prepareCall attaches single pantheon-broadcaster-sid without disturbing xcontext.CtxSID.
	multiPub := &Publisher{multiSID: true}
	baseCtx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxColor, "blue", xcontext.CtxSID, "42")
	callCtx, color, err := multiPub.prepareCall(WithTargetSID(baseCtx, 7))
	require.NoError(t, err)
	require.Equal(t, "blue", color)
	outMD, ok := metadata.FromOutgoingContext(callCtx)
	require.True(t, ok)
	require.Equal(t, []string{"7"}, outMD.Get(BroadcasterSIDHeader))
	require.EqualValues(t, 42, xcontext.SIDOrZero(callCtx))

	for _, badCtx := range []context.Context{
		baseCtx,
		WithTargetSID(baseCtx, 0),
		WithTargetSID(baseCtx, -1),
		WithTargetSID(WithTargetSID(baseCtx, 1), 7),
		WithTargetSID(metadata.AppendToOutgoingContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(xcontext.AppendToServerContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
		WithTargetSID(xcontext.AppendToClientContext(baseCtx, BroadcasterSIDHeader, "7"), 7),
	} {
		_, _, err := multiPub.prepareCall(badCtx)
		require.Error(t, err)
	}

	singlePub := &Publisher{multiSID: false}
	singleCtx, color, err := singlePub.prepareCall(baseCtx)
	require.NoError(t, err)
	require.Equal(t, "blue", color)
	outMD, _ = metadata.FromOutgoingContext(singleCtx)
	require.Empty(t, outMD.Get(BroadcasterSIDHeader))
	for _, badSingleCtx := range []context.Context{
		WithTargetSID(baseCtx, 7),
		metadata.AppendToOutgoingContext(baseCtx, BroadcasterSIDHeader, "7"),
		xcontext.AppendToServerContext(baseCtx, BroadcasterSIDHeader, "7"),
		xcontext.AppendToClientContext(baseCtx, BroadcasterSIDHeader, "7"),
	} {
		_, _, err = singlePub.prepareCall(badSingleCtx)
		require.Error(t, err)
	}
}
