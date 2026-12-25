package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
)

func NewRoomRegistrar(svc adminv1.RoomAdminServer) *RoomRegistrar {
	return &RoomRegistrar{
		svc: svc,
	}
}

type RoomRegistrar struct {
	svc adminv1.RoomAdminServer
}

func (r *RoomRegistrar) GrpcRegister(s *grpc.Server) {
	adminv1.RegisterRoomAdminServer(s, r.svc)
	slog.Info("Register room admin gRPC service")
}

func (r *RoomRegistrar) HttpRegister(s *http.Server) {
	adminv1.RegisterRoomAdminHTTPServer(s, r.svc)
	slog.Info("Register room admin HTTP service")
}
