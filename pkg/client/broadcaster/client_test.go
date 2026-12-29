package broadcaster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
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
