package server

import (
	"log/slog"
	nethttp "net/http"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/broadcastlog"
)

func rejectHTTPBroadcast(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodPost && r.URL.Path == "/broadcast" {
			w.WriteHeader(nethttp.StatusNotImplemented)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func NewHTTPServer(
	c *conf.Server, logger *slog.Logger,
	broadcasterSvc *service.BroadcasterService, gate *admission.Gate, callers *Callers,
) *http.Server {
	return NewHTTPServerWithScope(c, logger, broadcasterSvc, gate, callers, core.SingleServerScope())
}

func NewHTTPServerWithScope(
	c *conf.Server, logger *slog.Logger,
	broadcasterSvc *service.BroadcasterService, gate *admission.Gate, callers *Callers,
	scope core.Scope,
) *http.Server {
	filters := []http.FilterFunc{callers.http, gate.HTTP}
	switch {
	case scope.MultiSID:
		filters = append(filters, rejectHTTPMultiSID)
	case broadcasterSvc.DirectBroadcastEnabled():
		filters = append(filters, rejectHTTPBroadcast)
	}
	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(filters...),
		http.Middleware(
			middleware.Chain(
				broadcastlog.Recovery(logger, broadcastlog.RoleServer, broadcastlog.TransportHTTP),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				broadcastlog.Request(logger, broadcastlog.RoleServer, broadcastlog.TransportHTTP),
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
