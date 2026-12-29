package server

import (
	"log/slog"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/intra/filter"
	"github.com/go-pantheon/roma/app/room/internal/server/registry"
	roomadminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/serverlog"
	devmd "github.com/go-pantheon/roma/pkg/universe/middleware/dev"
)

var roomOperations = serverlog.AllowOperations(
	roomadminv1.RoomAdmin_GetById_FullMethodName,
)

func NewHTTPServer(
	c *conf.Server, logger *slog.Logger, filter *filter.HttpFilter,
	svcRg *registry.ServiceRegistrars, adminRg *registry.AdminRegistrars, gate *admission.Gate,
) *http.Server {
	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(gate.HTTP),
		http.Middleware(
			middleware.Chain(
				serverlog.Recovery(logger, serverlog.ComponentHTTP, roomOperations),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				devmd.Server(),
				serverlog.Request(logger, serverlog.ComponentHTTP, roomOperations),
				filter.Server(),
			)),
	}

	if c.Http.Network != "" {
		opts = append(opts, http.Network(c.Http.Network))
	}

	if c.Http.Addr != "" {
		opts = append(opts, http.Address(c.Http.Addr))
	}

	if c.Http.Timeout != nil {
		opts = append(opts, http.Timeout(c.Http.Timeout.AsDuration()))
	}

	svr := http.NewServer(opts...)

	for _, r := range svcRg.Rgs {
		r.HttpRegister(svr)
	}

	for _, r := range adminRg.Rgs {
		r.HttpRegister(svr)
	}

	return svr
}
