package server

import (
	"log/slog"
	"math"
	"time"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/broadcastlog"
	grpcgo "google.golang.org/grpc"
)

const defaultGRPCTimeout = 5 * time.Second

func NewGRPCServer(c *conf.Server, logger *slog.Logger, svc *service.BroadcasterService, gate *admission.Gate, callers *Callers) *grpc.Server {
	return NewGRPCServerWithScope(c, logger, svc, gate, callers, core.SingleServerScope())
}

func NewGRPCServerWithScope(c *conf.Server, logger *slog.Logger, svc *service.BroadcasterService, gate *admission.Gate, callers *Callers, scope core.Scope) *grpc.Server {
	chain := []middleware.Middleware{callers.unary, gate.Unary}
	if scope.MultiSID {
		chain = append(chain, multiSIDGuard(scope))
	} else {
		chain = append(chain, singleServerGuard())
	}
	chain = append(chain,
		broadcastlog.Recovery(logger, broadcastlog.RoleServer, broadcastlog.TransportGRPC),
		metadata.Server(),
		tracing.Server(),
		metrics.Server(),
		broadcastlog.Request(logger, broadcastlog.RoleServer, broadcastlog.TransportGRPC),
	)
	var opts = []grpc.ServerOption{
		grpc.Middleware(middleware.Chain(chain...)),
	}

	if c.Grpc.Network != "" {
		opts = append(opts, grpc.Network(c.Grpc.Network))
	}

	if c.Grpc.Addr != "" {
		opts = append(opts, grpc.Address(c.Grpc.Addr))
	}

	timeout := defaultGRPCTimeout
	if c.Grpc.Timeout != nil {
		timeout = c.Grpc.Timeout.AsDuration()
	}
	opts = append(opts, grpc.Timeout(timeout))

	opts = append(opts, grpc.Options(
		grpcgo.InitialConnWindowSize(1<<30),
		grpcgo.InitialWindowSize(1<<30),
		grpcgo.MaxConcurrentStreams(math.MaxInt32),
	))

	svr := grpc.NewServer(opts...)

	v1.RegisterPushServiceServer(svr, svc)

	return svr
}
