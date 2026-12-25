package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type StorageService struct {
	climsg.UnimplementedStorageServiceServer

	uc  *biz.StorageUseCase
	log *slog.Logger
}

func NewStorageService(logger *slog.Logger, uc *biz.StorageUseCase) climsg.StorageServiceServer {
	return &StorageService{
		uc:  uc,
		log: logger.With("module", "player/storage/gate/service"),
	}
}

func (s *StorageService) UsePack(ctx context.Context, req *climsg.CSUsePack) (*climsg.SCUsePack, error) {
	return s.uc.UsePack(ctx.(core.Context), req)
}
