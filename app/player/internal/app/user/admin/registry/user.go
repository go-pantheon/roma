package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/user/v1"
)

type UserRegistrar struct {
	user adminv1.UserAdminServer
}

func NewUserRegistrar(
	user adminv1.UserAdminServer,
) *UserRegistrar {
	return &UserRegistrar{
		user: user,
	}
}

func (r *UserRegistrar) GrpcRegister(s *grpc.Server) {
	adminv1.RegisterUserAdminServer(s, r.user)
	slog.Info("Register user admin gRPC service")
}

func (r *UserRegistrar) HttpRegister(s *http.Server) {
	adminv1.RegisterUserAdminHTTPServer(s, r.user)
	slog.Info("Register user admin HTTP service")
}
