package biz

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/room/internal/app/room/admin/domain"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
)

type RoomUseCase struct {
	log *slog.Logger

	do *domain.RoomDomain
}

func NewRoomUseCase(do *domain.RoomDomain,
	logger *slog.Logger,
) *RoomUseCase {
	uc := &RoomUseCase{
		log: logger.With("module", "room/admin/biz/room"),

		do: do,
	}

	return uc
}

func (uc *RoomUseCase) GetById(ctx context.Context, id int64) (g *adminv1.RoomProto, err error) {
	return uc.do.Load(ctx, id)
}
