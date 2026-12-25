package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type UserRegistrar struct {
	svc climsg.UserServiceServer
}

func NewUserRegistrar(svc climsg.UserServiceServer) *UserRegistrar {
	return &UserRegistrar{
		svc: svc,
	}
}

func (r *UserRegistrar) GrpcRegister(s *grpc.Server) {
	climsg.RegisterUserServiceServer(s, r.svc)
	slog.Info("Register user tcp gRPC service")
}

func (r *UserRegistrar) HttpRegister(s *http.Server) {
	climsg.RegisterUserServiceHTTPServer(s, r.svc)
	slog.Info("Register user tcp HTTP service")
}
