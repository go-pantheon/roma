package domain

import (
	"context"
	"log/slog"

	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
)

type RoomRepo interface {
	GetByID(ctx context.Context, id int64) (*adminv1.RoomProto, error)
}

type RoomDomain struct {
	log  *slog.Logger
	repo RoomRepo
}

func NewRoomDomain(pr RoomRepo, logger *slog.Logger) *RoomDomain {
	return &RoomDomain{
		repo: pr,
		log:  logger.With("module", "room/admin/domain/room")}
}

func (do *RoomDomain) Load(ctx context.Context, id int64) (u *adminv1.RoomProto, err error) {
	return do.repo.GetByID(ctx, id)
}
