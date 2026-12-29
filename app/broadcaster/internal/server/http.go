package server

import (
	"log/slog"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
)

func NewHTTPServer(
	c *conf.Server, logger *slog.Logger,
	broadcasterSvc *service.BroadcasterService, gate *admission.Gate, callers *Callers,
) *http.Server {
	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(callers.http, gate.HTTP),
		http.Middleware(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(logger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(logger),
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

	v1.RegisterPushServiceHTTPServer(svr, broadcasterSvc)

	return svr
}
