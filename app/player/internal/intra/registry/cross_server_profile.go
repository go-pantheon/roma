package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
)

// CrossServerProfileRegistrar registers CrossServerProfileService on gRPC only.
type CrossServerProfileRegistrar struct {
	profile intrav1.CrossServerProfileServiceServer
}

// NewCrossServerProfileRegistrar creates a gRPC-only registrar for CrossServerProfileService.
func NewCrossServerProfileRegistrar(profile intrav1.CrossServerProfileServiceServer) *CrossServerProfileRegistrar {
	return &CrossServerProfileRegistrar{profile: profile}
}

func (r *CrossServerProfileRegistrar) GrpcRegister(s *grpc.Server) {
	if r == nil || r.profile == nil {
		return
	}
	intrav1.RegisterCrossServerProfileServiceServer(s, r.profile)
	slog.Info("Register cross-server profile gRPC service")
}

func (r *CrossServerProfileRegistrar) HttpRegister(*http.Server) {
	slog.Info("Ignore register cross-server profile HTTP service")
}
