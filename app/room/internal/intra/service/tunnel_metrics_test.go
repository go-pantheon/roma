package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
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

type tailErrStream struct {
	*fragmentStream
	tailErr error
}

func (s *tailErrStream) Recv() (*intra.TunnelRequest, error) {
	p, err := s.fragmentStream.Recv()
	if errors.Is(err, io.EOF) && s.tailErr != nil {
		return nil, s.tailErr
	}
	return p, err
}

type fencableNode struct {
	frameRepo
	valid atomic.Bool
}

func (n *fencableNode) Valid() bool { return n.valid.Load() }

type recvNotifyStream struct {
	grpc.ServerStream
	target int32
	calls  atomic.Int32
	hit    chan struct{}
	once   sync.Once
}

func (s *recvNotifyStream) RecvMsg(m any) error {
	if s.calls.Add(1) == s.target {
		s.once.Do(func() { close(s.hit) })
	}
	return s.ServerStream.RecvMsg(m)
}

func roomStreamCloseVal(t *testing.T, reg *prometheus.Registry, stage, cause string) float64 {
	t.Helper()
	want := map[string]string{"service": sli.ServiceRoom}
	if stage != "" {
		want["stage"] = stage
	}
	if cause != "" {
		want["cause"] = cause
	}
	return roomCounterVal(t, reg, "pantheon_service_room_stream_closes_total", want)
}

func assertRoomCloseCrossFamilyEquations(t *testing.T, reg *prometheus.Registry) {
	t.Helper()
	otherErrReq := roomCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{
		"op": sli.OpOther, "outcome": sli.OutcomeError,
	})
	closeErrSum := roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseCanceled) +
		roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseOtherError) +
		roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseCanceled) +
		roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseOtherError)
	require.Equal(t, otherErrReq, closeErrSum)

	invalidRej := roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{
		"reason": sli.ReasonInvalidArgument,
	})
	midFragEOF := roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseEOF)
	require.GreaterOrEqual(t, invalidRej, midFragEOF)

	require.Equal(t, uint64(roomCounterVal(t, reg, "pantheon_service_requests_total", nil)), roomDurationCount(t, reg))
}

func TestRoomStreamCloseAllPathsAndConservation(t *testing.T) {
	t.Parallel()

	newSvc := func(t *testing.T) (*TunnelService, *prometheus.Registry) {
		t.Helper()
		reg := prometheus.NewRegistry()
		rec := sli.NewRecorder(sli.ServiceRoom, reg)
		svc := testTunnel(t, nil).(*TunnelService)
		svc.sli = rec
		return svc, reg
	}

	detailData, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)

	// 1. Non-receive pre-bind / hello EOF / hello Canceled / TunnelProbe: zero close increments.
	t.Run("non_receive_prebind_and_probe_zero", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)
		pctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			xcontext.CtxUID, "11", xcontext.CtxOID, "72", xcontext.CtxColor, "green",
			xcontext.CtxStatus, "1", xcontext.CtxSID, "5", "pantheon-probe", "1",
		))
		_ = svc.Tunnel(&probeStream{ctx: pctx})
		require.ErrorIs(t, svc.Tunnel(&fragmentStream{}), io.EOF)
		require.Equal(t, codes.Canceled, status.Code(svc.Tunnel(&tailErrStream{
			fragmentStream: &fragmentStream{},
			tailErr:        status.Error(codes.Canceled, "hello canceled"),
		})))
		badMD := gateMetadata("72")
		badMD.Set(xcontext.CtxColor, "blue")
		require.Equal(t, codes.PermissionDenied, status.Code(svc.Tunnel(&fragmentStream{md: badMD})))
		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, "", ""))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 2. P3 first_frame EOF vs Canceled (status & context.Canceled) vs other_error.
	t.Run("p3_first_frame_eof_canceled_and_other_error", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)

		// P3 EOF after 1 detail
		sEOF := signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: detailData}})
		require.NoError(t, svc.Tunnel(sEOF))

		// P3 status.Canceled
		sStatusCancel := &tailErrStream{
			fragmentStream: signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 2, ConnId: 5, Data: detailData}}),
			tailErr:        status.Error(codes.Canceled, "context canceled"),
		}
		require.Equal(t, codes.Canceled, status.Code(svc.Tunnel(sStatusCancel)))

		// P3 raw context.Canceled
		sCtxCancel := &tailErrStream{
			fragmentStream: signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 3, ConnId: 5, Data: detailData}}),
			tailErr:        context.Canceled,
		}
		require.ErrorIs(t, svc.Tunnel(sCtxCancel), context.Canceled)

		// P3 Unavailable (other_error)
		sUnavail := &tailErrStream{
			fragmentStream: signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 4, ConnId: 5, Data: detailData}}),
			tailErr:        status.Error(codes.Unavailable, "transport closing"),
		}
		require.Equal(t, codes.Unavailable, status.Code(svc.Tunnel(sUnavail)))

		require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseEOF))
		require.Equal(t, float64(2), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseCanceled))
		require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseOtherError))
		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageMidFragment, ""))
		require.Equal(t, float64(2), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorOther}))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorUnavailable}))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 3. P4 mid_fragment EOF vs Canceled vs other_error.
	t.Run("p4_mid_fragment_eof_canceled_and_other_error", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)

		// P4 EOF (fragment 0 only -> InvalidArgument rejection + mid_fragment/eof)
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(signedStream(t, detailFragments(t, 72)[:1]))))

		// P4 Canceled
		sCancel := &tailErrStream{
			fragmentStream: signedStream(t, detailFragments(t, 72)[:1]),
			tailErr:        status.Error(codes.Canceled, "mid-frag canceled"),
		}
		require.Equal(t, codes.Canceled, status.Code(svc.Tunnel(sCancel)))

		// P4 Unavailable (other_error)
		sUnavail := &tailErrStream{
			fragmentStream: signedStream(t, detailFragments(t, 72)[:1]),
			tailErr:        status.Error(codes.Unavailable, "mid-frag transport drop"),
		}
		require.Equal(t, codes.Unavailable, status.Code(svc.Tunnel(sUnavail)))

		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, ""))
		require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseEOF))
		require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseCanceled))
		require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageMidFragment, sli.CloseOtherError))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonInvalidArgument}))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorOther}))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorUnavailable}))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 4. Negative: P3/P4 protocol rejections and P6 business errors (incl. unclassified Go error) must NOT increment close counters.
	t.Run("rejections_and_business_errors_zero_close", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)

		// P3 protocol rejection: invalid initial packet (FragIndex != 0)
		badFirst := signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, FragId: 1, FragCount: 2, FragIndex: 1, Data: []byte{1}}})
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(badFirst)))

		// P4 protocol rejection: mismatched second fragment
		badFrag := detailFragments(t, 72)
		badFrag[1].FragId++
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(signedStream(t, badFrag))))

		// P6 business error (unclassified Go error -> room_detail/other) + ReadBusy (followed by EOF on stream end)
		svc.svc.Room = &errDetailHandler{err: errors.New("db boom")}
		require.NoError(t, svc.Tunnel(signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: detailData}})))
		svc.svc.Room = &errDetailHandler{err: space.ErrReadBusy}
		require.NoError(t, svc.Tunnel(signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: detailData}})))

		// The 2 successful stream runs above ended with P3 io.EOF; zero canceled/other_error/mid_fragment!
		require.Equal(t, float64(2), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseEOF))
		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseCanceled))
		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseOtherError))
		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageMidFragment, ""))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": "room_detail", "error_class": sli.ErrorOther}))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonReadBusy}))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 5. Negative: admission rejection during drain in P3 must NOT increment close counters or errors.
	t.Run("admission_rejected_in_p3_zero_close", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)
		node := frameNode{}
		g := admission.New(node)
		g.SetOnReject(func(d time.Duration) {
			svc.sli.RecordRejected(sli.OpOther, sli.ReasonAdmissionClosed, d)
		})
		g.Refresh(t.Context(), func(context.Context) error { return nil })

		lis := bufconn.Listen(1 << 20)
		srv := grpc.NewServer(grpc.StreamInterceptor(g.Stream))
		intra.RegisterTunnelServiceServer(srv, svc)
		serveErr := make(chan error, 1)
		go func() { serveErr <- srv.Serve(lis) }()
		t.Cleanup(func() {
			srv.Stop()
			if err := lis.Close(); err != nil {
				t.Errorf("bufconn listener close error: %v", err)
			}
			if err := <-serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				t.Errorf("bufconn server serve error: %v", err)
			}
		})

		cc, err := grpc.NewClient(
			"passthrough:///room-admission-close",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			if err := cc.Close(); err != nil {
				t.Errorf("bufconn client close error: %v", err)
			}
		})

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(ctx, gateMetadata("72")))
		require.NoError(t, err)
		require.NoError(t, stream.Send(hello(72)))
		ack, err := stream.Recv()
		require.NoError(t, err)

		require.Equal(t, "draining", g.BeginDrain().State)
		req := detailFragments(t, 72)[0]
		signFrame(t, req, ack.Envelope)
		require.NoError(t, stream.Send(req))
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, "drained", g.Status().State)

		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, "", ""))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonAdmissionClosed}))
		require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_errors_total", nil))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 6. Negative: plain ErrReadWindowFull rejections must NOT increment close counters.
	t.Run("plain_read_window_full_zero_close", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			svc, reg := newSvc(t)
			for range 1024 {
				s := signedStream(t, windowCommands(t, 1))
				markRead(t, s.parts[1], 1)
				require.NoError(t, svc.Tunnel(s))
			}
			beforeEOF := roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseEOF)
			require.Equal(t, float64(1024), beforeEOF)

			// Two rejected plain reads on one stream: 2 read_window_full rejections, only +1 trailing EOF.
			parts := windowCommands(t, 2)
			s := signedStream(t, parts)
			markRead(t, parts[0], 1)
			markRead(t, parts[1], 2)
			require.NoError(t, svc.Tunnel(s))

			require.Equal(t, float64(2), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonReadWindowFull}))
			require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_errors_total", nil))
			require.Equal(t, beforeEOF+1, roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseEOF))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseCanceled))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseOtherError))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageMidFragment, ""))
			assertRoomCloseCrossFamilyEquations(t, reg)
		})
	})

	// 7. Negative: plain ErrWindowFull rejections (and rejectFull send error) must NOT increment close counters.
	t.Run("plain_command_window_full_zero_close", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			svc, reg := newSvc(t)
			parts := windowCommands(t, windowSize+2)
			require.NoError(t, svc.Tunnel(&windowStream{fragmentStream: signedStream(t, parts)}))

			// Also verify rejectFull Send failure records named-op error without incrementing close counters.
			pending := windowCommands(t, 1)
			pending[0].Index = windowSize + 3
			failed := &windowStream{
				fragmentStream: signedStream(t, pending),
				sendErr:        status.Error(codes.Unavailable, "reject send failed"),
			}
			require.Equal(t, codes.Unavailable, status.Code(svc.Tunnel(failed)))

			require.Equal(t, float64(windowSize), roomCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "room_detail", "outcome": sli.OutcomeOK}))
			require.Equal(t, float64(2), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonCommandWindowFull}))
			require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_errors_total", map[string]string{"op": "room_detail", "error_class": sli.ErrorUnavailable}))
			require.Equal(t, float64(1), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseEOF))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseCanceled))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageFirstFrame, sli.CloseOtherError))
			require.Equal(t, float64(0), roomStreamCloseVal(t, reg, sli.StageMidFragment, ""))
			assertRoomCloseCrossFamilyEquations(t, reg)
		})
	})

	// 8. Negative: admission rejection during drain in P4 (mid-fragment) must NOT increment close counters or errors.
	t.Run("admission_rejected_in_p4_zero_close", func(t *testing.T) {
		t.Parallel()
		svc, reg := newSvc(t)
		node := frameNode{}
		g := admission.New(node)
		g.SetOnReject(func(d time.Duration) {
			svc.sli.RecordRejected(sli.OpOther, sli.ReasonAdmissionClosed, d)
		})
		g.Refresh(t.Context(), func(context.Context) error { return nil })

		inP4 := make(chan struct{})
		observeP4 := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			return h(srv, &recvNotifyStream{ServerStream: ss, target: 3, hit: inP4})
		}

		lis := bufconn.Listen(1 << 20)
		srv := grpc.NewServer(grpc.ChainStreamInterceptor(g.Stream, observeP4))
		intra.RegisterTunnelServiceServer(srv, svc)
		serveErr := make(chan error, 1)
		go func() { serveErr <- srv.Serve(lis) }()
		t.Cleanup(func() {
			srv.Stop()
			if err := lis.Close(); err != nil {
				t.Errorf("bufconn listener close error: %v", err)
			}
			if err := <-serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				t.Errorf("bufconn server serve error: %v", err)
			}
		})

		cc, err := grpc.NewClient(
			"passthrough:///room-admission-p4-close",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			if err := cc.Close(); err != nil {
				t.Errorf("bufconn client close error: %v", err)
			}
		})

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(ctx, gateMetadata("72")))
		require.NoError(t, err)
		require.NoError(t, stream.Send(hello(72)))
		ack, err := stream.Recv()
		require.NoError(t, err)

		frags := detailFragments(t, 72)
		require.GreaterOrEqual(t, len(frags), 2)
		signFrame(t, frags[0], ack.Envelope)
		signFrame(t, frags[1], ack.Envelope)
		require.NoError(t, stream.Send(frags[0]))

		select {
		case <-inP4:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for P4 mid-fragment receive: %v", ctx.Err())
		}

		require.Equal(t, "draining", g.BeginDrain().State)
		require.NoError(t, stream.Send(frags[1]))
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, "drained", g.Status().State)

		require.Equal(t, float64(0), roomStreamCloseVal(t, reg, "", ""))
		require.Equal(t, float64(1), roomCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": sli.ReasonAdmissionClosed}))
		require.Equal(t, float64(0), roomCounterVal(t, reg, "pantheon_service_errors_total", nil))
		assertRoomCloseCrossFamilyEquations(t, reg)
	})

	// 9. Fenced / binding-lost (!s.binding.Valid() -> Unavailable) in P3 and P4 maps to other_error.
	t.Run("binding_lost_fenced_p3_and_p4_other_error", func(t *testing.T) {
		t.Parallel()

		newFencableSvc := func(t *testing.T) (*TunnelService, *prometheus.Registry, *fencableNode) {
			t.Helper()
			reg := prometheus.NewRegistry()
			rec := sli.NewRecorder(sli.ServiceRoom, reg)
			node := &fencableNode{}
			node.valid.Store(true)
			uc, drain := biz.NewRoomUseCase(frameRepo{}, node)
			t.Cleanup(drain)
			svc := NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{}), uc).(*TunnelService)
			svc.sli = rec
			return svc, reg, node
		}

		// P3 first-frame binding lost
		svcP3, regP3, nodeP3 := newFencableSvc(t)
		sP3 := &windowStream{
			fragmentStream: signedStream(t, []*intra.TunnelRequest{{Obj: 72, Index: 1, ConnId: 5, Data: detailData}}),
			before:         func(*intra.TunnelRequest) { nodeP3.valid.Store(false) },
		}
		require.Equal(t, codes.Unavailable, status.Code(svcP3.Tunnel(sP3)))
		require.Equal(t, float64(1), roomStreamCloseVal(t, regP3, sli.StageFirstFrame, sli.CloseOtherError))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP3, sli.StageFirstFrame, sli.CloseEOF))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP3, sli.StageFirstFrame, sli.CloseCanceled))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP3, sli.StageMidFragment, ""))
		require.Equal(t, float64(1), roomCounterVal(t, regP3, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorUnavailable}))
		assertRoomCloseCrossFamilyEquations(t, regP3)

		// P4 mid-fragment binding lost
		svcP4, regP4, nodeP4 := newFencableSvc(t)
		sP4 := &windowStream{
			fragmentStream: signedStream(t, detailFragments(t, 72)),
			before: func(p *intra.TunnelRequest) {
				if p.FragIndex == 1 {
					nodeP4.valid.Store(false)
				}
			},
		}
		require.Equal(t, codes.Unavailable, status.Code(svcP4.Tunnel(sP4)))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP4, sli.StageFirstFrame, ""))
		require.Equal(t, float64(1), roomStreamCloseVal(t, regP4, sli.StageMidFragment, sli.CloseOtherError))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP4, sli.StageMidFragment, sli.CloseEOF))
		require.Equal(t, float64(0), roomStreamCloseVal(t, regP4, sli.StageMidFragment, sli.CloseCanceled))
		require.Equal(t, float64(1), roomCounterVal(t, regP4, "pantheon_service_errors_total", map[string]string{"op": sli.OpOther, "error_class": sli.ErrorUnavailable}))
		assertRoomCloseCrossFamilyEquations(t, regP4)
	})
}
