package server

import (
	"log/slog"
	"math"
	"time"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/serverlog"
	"github.com/go-pantheon/roma/pkg/sli"
	"google.golang.org/grpc"
)

// NewGRPCServer new a gRPC server.
func NewGRPCServer(
	c *conf.Server, logger *slog.Logger, filter *filter.GrpcFilter,
	svcRg *registry.ServiceRegistrars, adminRg *registry.AdminRegistrars, node ownership.Node, gate *admission.Gate,
) *kgrpc.Server {
	rec := sli.DefaultPlayer()
	gate.SetOnReject(func(d time.Duration) {
		rec.RecordRejected(sli.OpOther, sli.ReasonAdmissionClosed, d)
	})
	var opts = []kgrpc.ServerOption{
		kgrpc.StreamInterceptor(ownership.ProbeContext(node), gate.Stream),
		kgrpc.Middleware(
			gate.Unary,
			middleware.Chain(
				serverlog.Recovery(logger, serverlog.ComponentGRPC, playerGRPCOperations),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				serverlog.Request(logger, serverlog.ComponentGRPC, playerGRPCOperations),
				filter.Server(),
			),
		),
	}

	if c.Grpc.Network != "" {
		opts = append(opts, kgrpc.Network(c.Grpc.Network))
	}

	if c.Grpc.Addr != "" {
		opts = append(opts, kgrpc.Address(c.Grpc.Addr))
	}

	if c.Grpc.Timeout != nil {
		opts = append(opts, kgrpc.Timeout(c.Grpc.Timeout.AsDuration()))
	}

	opts = append(opts, kgrpc.Options(
		grpc.InitialConnWindowSize(1<<30),
		grpc.InitialWindowSize(1<<30),
		grpc.MaxConcurrentStreams(math.MaxInt32),
	))

	svr := kgrpc.NewServer(opts...)

	for _, r := range svcRg.Rgs {
		r.GrpcRegister(svr)
	}

	for _, r := range adminRg.Rgs {
		r.GrpcRegister(svr)
	}

	return svr
}
