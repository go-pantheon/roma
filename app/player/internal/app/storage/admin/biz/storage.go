package biz

import (
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
)

type StorageUseCase struct {
	log *slog.Logger
	do  *domain.StorageDomain
}

func NewStorageUseCase(logger *slog.Logger, storageDo *domain.StorageDomain) *StorageUseCase {
	uc := &StorageUseCase{
		log: logger.With("module", "player/storage/admin/biz"),
		do:  storageDo,
	}

	return uc
}

func (uc *StorageUseCase) AddItems(ctx core.Context, req *adminv1.AddItemRequest) (itemAmounts map[int64]uint64, err error) {
	// TODO
	return
}
