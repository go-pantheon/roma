package registry

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

func NewStorageRegistrar(svc climsg.StorageServiceServer) *StorageRegistrar {
	return &StorageRegistrar{
		svc: svc,
	}
}

type StorageRegistrar struct {
	svc climsg.StorageServiceServer
}

func (r *StorageRegistrar) GrpcRegister(s *grpc.Server) {
	climsg.RegisterStorageServiceServer(s, r.svc)
	slog.Info("Register storage gate gRPC service")
}

func (r *StorageRegistrar) HttpRegister(s *http.Server) {
	climsg.RegisterStorageServiceHTTPServer(s, r.svc)
	slog.Info("Register storage gate HTTP service")
}
