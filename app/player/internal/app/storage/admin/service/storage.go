package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/admin/biz"
	"github.com/go-pantheon/roma/app/player/internal/core"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
)

type StorageAdmin struct {
	adminv1.UnimplementedStorageAdminServer

	mgr *core.Manager
	uc  *biz.StorageUseCase
	log *slog.Logger
}

func NewStorageAdmin(logger *slog.Logger, mgr *core.Manager, uc *biz.StorageUseCase) adminv1.StorageAdminServer {
	return &StorageAdmin{
		log: logger.With("module", "player/storage/admin/service"),
		mgr: mgr,
		uc:  uc,
	}
}

func (s *StorageAdmin) AddItem(ctx context.Context, req *adminv1.AddItemRequest) (*adminv1.AddItemResponse, error) {
	amounts, err := s.uc.AddItems(ctx.(core.Context), req)
	if err != nil {
		return nil, err
	}

	return &adminv1.AddItemResponse{
		Items: amounts,
	}, nil
}
