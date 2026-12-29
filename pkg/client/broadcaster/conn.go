package broadcaster

import (
	"context"
	"log/slog"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/registry"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/router/balancer"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/router/routetable/redis"
	"github.com/go-pantheon/roma/pkg/broadcastlog"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
)

const (
	serviceName     = "roma.broadcaster.service"
	gateServiceName = "janus.gate.interface"
)

type Conn struct {
	*conn.Conn
}

func NewConn(logger *slog.Logger, _ *GateRouteTable, r registry.Discovery) (*Conn, error) {
	cc, err := kgrpc.NewClient(context.Background(),
		kgrpc.WithEndpoint("discovery:///"+serviceName),
		kgrpc.WithDiscovery(r),
		kgrpc.WithSubset(0),
		kgrpc.WithNodeFilter(balancer.NewFilter()),
		kgrpc.WithOptions(grpc.WithDisableRetry()),
		kgrpc.WithMiddleware(
			broadcastlog.Recovery(logger, "client", "grpc"),
			metadata.Client(),
			tracing.Client(),
			metrics.Client(),
			broadcastlog.Request(logger, "client", "grpc"),
		),
	)
	if err != nil {
		return nil, err
	}

	return &Conn{
		Conn: &conn.Conn{ClientConnInterface: cc},
	}, nil
}

type GateRouteTable struct {
	routetable.ReadOnlyRouteTable
}

func NewGateRouteTable(db goredis.UniversalClient) *GateRouteTable {
	return &GateRouteTable{
		ReadOnlyRouteTable: routetable.NewReadOnlyRouteTable(redis.New(db), gateServiceName),
	}
}
