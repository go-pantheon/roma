package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
)

type IntraRegistrar struct {
	tunnel intrav1.TunnelServiceServer
}

func NewIntraRegistrar(tunnel intrav1.TunnelServiceServer) *IntraRegistrar {
	return &IntraRegistrar{
		tunnel: tunnel,
	}
}

func (r *IntraRegistrar) GrpcRegister(s *grpc.Server) {
	intrav1.RegisterTunnelServiceServer(s, r.tunnel)
	slog.Info("Register infra gRPC service")
}

func (r *IntraRegistrar) HttpRegister(s *http.Server) {
	slog.Info("Ignore register infra HTTP service")
}
