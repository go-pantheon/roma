package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/room/internal/app/room/admin/biz"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
)

type RoomAdmin struct {
	adminv1.UnimplementedRoomAdminServer

	log *slog.Logger
	uc  *biz.RoomUseCase
}

func NewRoomAdmin(logger *slog.Logger, uc *biz.RoomUseCase) adminv1.RoomAdminServer {
	return &RoomAdmin{
		log: logger.With("module", "room/admin/service/room"),
		uc:  uc,
	}
}

func (s *RoomAdmin) GetById(ctx context.Context, req *adminv1.GetByIdRequest) (*adminv1.GetByIdResponse, error) {
	p, err := s.uc.GetById(ctx, req.Id)
	if err != nil {
		return nil, err
	}

	return &adminv1.GetByIdResponse{
		Item: p,
	}, nil
}
