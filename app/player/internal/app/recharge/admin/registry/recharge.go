package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/recharge/v1"
)

type RechargeRegistrar struct {
	recharge adminv1.RechargeAdminServer
}

func NewRechargeRegistrar(
	recharge adminv1.RechargeAdminServer,
) *RechargeRegistrar {
	return &RechargeRegistrar{
		recharge: recharge,
	}
}

func (r *RechargeRegistrar) GrpcRegister(s *grpc.Server) {
	adminv1.RegisterRechargeAdminServer(s, r.recharge)
	slog.Info("Register recharge admin gRPC service")
}

func (r *RechargeRegistrar) HttpRegister(s *http.Server) {
	adminv1.RegisterRechargeAdminHTTPServer(s, r.recharge)
	slog.Info("Register recharge admin HTTP service")
}
