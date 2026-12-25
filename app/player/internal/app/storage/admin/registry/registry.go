package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
)

func NewStorageRegistrar(svc adminv1.StorageAdminServer) *StorageRegistrar {
	return &StorageRegistrar{
		svc: svc,
	}
}

type StorageRegistrar struct {
	svc adminv1.StorageAdminServer
}

func (r *StorageRegistrar) GrpcRegister(s *grpc.Server) {
	adminv1.RegisterStorageAdminServer(s, r.svc)
	slog.Info("Register storage admin gRPC service")
}

func (r *StorageRegistrar) HttpRegister(s *http.Server) {
	adminv1.RegisterStorageAdminHTTPServer(s, r.svc)
	slog.Info("Register storage admin HTTP service")
}
