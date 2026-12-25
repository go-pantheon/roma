package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type DevRegistrar struct {
	svc climsg.DevServiceServer
}

func NewDevRegistrar(svc climsg.DevServiceServer) *DevRegistrar {
	return &DevRegistrar{
		svc: svc,
	}
}

func (r *DevRegistrar) GrpcRegister(s *grpc.Server) {
	climsg.RegisterDevServiceServer(s, r.svc)
	slog.Info("Register dev gRPC service")
}

func (r *DevRegistrar) HttpRegister(s *http.Server) {
	climsg.RegisterDevServiceHTTPServer(s, r.svc)
	slog.Info("Register dev HTTP service")
}
