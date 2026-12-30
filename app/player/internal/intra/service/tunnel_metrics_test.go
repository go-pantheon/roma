package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	usersvc "github.com/go-pantheon/roma/app/player/internal/app/user/gate/service"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func playerCounterVal(t *testing.T, reg *prometheus.Registry, metric string, want map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != metric {
			continue
		}
		var sum float64
		for _, m := range mf.GetMetric() {
			got := make(map[string]string, len(m.GetLabel()))
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			ok := true
			for k, v := range want {
				if got[k] != v {
					ok = false
					break
				}
			}
			if ok {
				sum += m.GetCounter().GetValue()
			}
		}
		return sum
	}
	return 0
}

func playerDurationCount(t *testing.T, reg *prometheus.Registry) uint64 {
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

func servePlayerSLI(t *testing.T, g *gateStore, rec *sli.Recorder, user msg.UserServiceServer, opts ...grpc.ServerOption) intra.TunnelServiceClient {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	do := domain.NewUserDomain(userStore{g})
	m, stop := core.NewManagerWithSID(log, g, do, startup.ServerID(5))
	t.Cleanup(stop)
	if user == nil {
		user = &loginServer{UserServiceServer: usersvc.NewUserService(log, biz.NewUserUseCase(m, do, storage.NewStorageDomain(log), log))}
	}
	svc := NewTunnelService(log, m, services.NewPlayerServices(nil, nil, nil, nil, user)).(*TunnelService)
	svc.sli = rec
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(opts...)
	intra.RegisterTunnelServiceServer(server, svc)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	t.Cleanup(server.Stop)
	cc, err := grpc.NewClient("passthrough:///player-sli", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return intra.NewTunnelServiceClient(cc)
}

func TestPlayerSLIMetricsRedirectDuplicatePushExcludedAndDrainNoDoubleCount(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := sli.NewRecorder(sli.ServicePlayer, reg)

	// 1. Probe stream must produce ZERO metrics.
	gProbe := new(gateStore)
	cliProbe := servePlayerSLI(t, gProbe, rec, nil, grpc.ChainStreamInterceptor(ownership.ProbeContext(gProbe)))
	pctx := metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "5", "pantheon-probe", "1")
	pst, err := cliProbe.Tunnel(pctx)
	require.NoError(t, err)
	_ = pst.CloseSend()
	_, _ = pst.Recv()
	require.Equal(t, float64(0), playerCounterVal(t, reg, "pantheon_service_requests_total", nil))

	// 2. Redirect (OwnedError returns nil after Send) -> bind/rejected/fenced_or_redirect.
	gRedir := &gateStore{redirect: true}
	cliRedir := servePlayerSLI(t, gRedir, rec, nil)
	stRedir := open(t, cliRedir)
	ackRedir := bind(t, stRedir, "redir")
	require.Equal(t, "other", ackRedir.RedirectBoot)
	_, err = stRedir.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, float64(1), playerCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "fenced_or_redirect"}))
	require.Equal(t, float64(0), playerCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "bind", "outcome": "ok"}))

	// 3. Normal bind + Login (unsolicited Push excluded!) + Duplicate command (silent nil -> rejected/duplicate) + Normal EOF (zero reject).
	g := new(gateStore)
	gate := admission.New(g)
	gate.SetOnReject(func(d time.Duration) {
		rec.RecordRejected(sli.OpOther, sli.ReasonAdmissionClosed, d)
	})
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	cli := servePlayerSLI(t, g, rec, nil, grpc.ChainStreamInterceptor(ownership.ProbeContext(g), gate.Stream))
	st := open(t, cli)
	b := bind(t, st, "s1")
	req := command(t, b, "cmd-1")
	require.NoError(t, st.Send(req))
	require.NoError(t, st.Send(req)) // duplicate
	// Receive push + login reply.
	_, err = st.Recv()
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	require.NoError(t, st.CloseSend())
	_, err = st.Recv()
	require.ErrorIs(t, err, io.EOF)

	require.Equal(t, float64(1), playerCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "bind", "outcome": "ok"}))
	require.Equal(t, float64(1), playerCounterVal(t, reg, "pantheon_service_requests_total", map[string]string{"op": "player", "outcome": "ok"}))
	require.Equal(t, float64(1), playerCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "duplicate"}))
	// Normal close must produce ZERO admission_closed rejections.
	require.Equal(t, float64(0), playerCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "admission_closed"}))

	// 4. Pre-drain RecvMsg rejection must count EXACTLY 1 admission_closed and 0 errors (no double count).
	st2 := open(t, cli)
	b2 := bind(t, st2, "s2")
	require.Equal(t, "draining", gate.BeginDrain().State)
	require.NoError(t, st2.Send(command(t, b2, "late-cmd")))
	_, err = st2.Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, float64(1), playerCounterVal(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "admission_closed"}))
	require.Equal(t, float64(0), playerCounterVal(t, reg, "pantheon_service_errors_total", nil))
	require.Equal(t, uint64(playerCounterVal(t, reg, "pantheon_service_requests_total", nil)), playerDurationCount(t, reg))
}
