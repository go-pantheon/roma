package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func roomCounterVal(t *testing.T, reg *prometheus.Registry, metric string, want map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != metric {
			continue
		}
		var sum float64
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), want) {
				sum += m.GetCounter().GetValue()
			}
		}
		return sum
	}
	return 0
}

func roomDurationCount(t *testing.T, reg *prometheus.Registry) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != "pantheon_service_request_duration_seconds" {
			continue
		}
		var sum uint64
		for _, m := range mf.GetMetric() {
			sum += m.GetHistogram().GetSampleCount()
		}
		return sum
	}
	return 0
}

func matchLabels(pairs []*dto.LabelPair, want map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	got := make(map[string]string, len(pairs))
	for _, lp := range pairs {
		got[lp.GetName()] = lp.GetValue()
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

type errDetailHandler struct {
	detailServer
	err error
}

func (h *errDetailHandler) RoomDetail(context.Context, *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	return nil, h.err
}

type probeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (p *probeStream) Context() context.Context { return p.ctx }
func (p *probeStream) Recv() (*intra.TunnelRequest, error) {
	return &intra.TunnelRequest{}, nil
}
func (p *probeStream) Send(*intra.TunnelResponse) error { return nil }

func TestRoomSLIMetricsBranchesAndNonErrorReturns(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := sli.NewRecorder(sli.ServiceRoom, reg)

	// 1. Probe stream must produce ZERO metrics.
	svc := testTunnel(t, nil).(*TunnelService)
	svc.sli = rec
	pctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
		xcontext.CtxUID, "11", xcontext.CtxOID, "72", xcontext.CtxColor, "green",
		xcontext.CtxStatus, "1", xcontext.CtxSID, "5", "pantheon-probe", "1",
	))
	_ = svc.Tunnel(&probeStream{ctx: pctx})
	require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_requests_total", nil))

	// 2. Normal bind + RoomDetail ok + ReadBusy (non-error return) + fallback SCServerUnexpectedErr (non-error return!).
	data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	parts := []*intra.TunnelRequest{
		{Obj: 72, Index: 1, ConnId: 5, Data: data},
	}
	s := signedStream(t, parts)
	require.NoError(t, svc.Tunnel(s))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "bind", "outcome": "ok"}))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "room_detail", "outcome": "ok"}))

	// 3. ReadBusy -> rejected{reason="read_busy"} (not ok, not error).
	svc.svc.Room = &errDetailHandler{err: space.ErrReadBusy}
	require.NoError(t, svc.Tunnel(signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: data}})))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "read_busy"}))

	// 4. RoomHandle internal failure -> handle() wraps into SCServerUnexpectedErr and returns nil; MUST count as error, NOT ok!
	svc.svc.Room = &errDetailHandler{err: errors.New("db boom")}
	require.NoError(t, svc.Tunnel(signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: data}})))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": "room_detail"}))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "room_detail", "outcome": "ok"}))

	// Conservation check: duration_count == sum(requests_total).
	require.Equal(t, uint64(roomCounterVal(t, reg, "pantheon_service_requests_total", nil)), roomDurationCount(t, reg))
}

func TestRoomAdmissionClosedNoDoubleCountAndNormalCloseZeroReject(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := sli.NewRecorder(sli.ServiceRoom, reg)
	g := admission.New(new(staticRoomNode))
	g.SetOnReject(func(d time.Duration) {
		rec.RecordRejected("other", "admission_closed", d)
	})
	info := &grpc.StreamServerInfo{FullMethod: intra.TunnelService_Tunnel_FullMethodName}
	ss := &probeStream{ctx: t.Context()}
	err := g.Stream(nil, ss, info, func(any, grpc.ServerStream) error {
		t.Fatal("should not reach handler when not ready")
		return nil
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.True(t, admission.IsAdmissionRejected(err))
	require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "admission_closed"}))
	require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_errors_total", nil))
}

type staticRoomNode struct{}

func (*staticRoomNode) BootID() string                              { return "BOOT0000000000000000000001" }
func (*staticRoomNode) Valid() bool                                 { return true }
func (*staticRoomNode) Alive(context.Context, string) (bool, error) { return true, nil }
func (*staticRoomNode) Retire()                                     {}
