package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

func NewHeroRegistrar(svc climsg.HeroServiceServer) *HeroRegistrar {
	return &HeroRegistrar{
		svc: svc,
	}
}

type HeroRegistrar struct {
	svc climsg.HeroServiceServer
}

func (r *HeroRegistrar) GrpcRegister(s *grpc.Server) {
	climsg.RegisterHeroServiceServer(s, r.svc)
	slog.Info("Register hero tcp gRPC service")
}

func (r *HeroRegistrar) HttpRegister(s *http.Server) {
	climsg.RegisterHeroServiceHTTPServer(s, r.svc)
	slog.Info("Register hero tcp HTTP service")
}
