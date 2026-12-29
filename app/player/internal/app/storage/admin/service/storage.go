package service

import (
	"context"

	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type StorageAdmin struct {
	adminv1.UnimplementedStorageAdminServer
}

func NewStorageAdmin() adminv1.StorageAdminServer {
	return &StorageAdmin{}
}

func (*StorageAdmin) AddItem(context.Context, *adminv1.AddItemRequest) (*adminv1.AddItemResponse, error) {
	return nil, status.Error(codes.Unimplemented, "StorageAdmin.AddItem is not implemented")
}
