package service

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/biz"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
)

type GamedataAdmin struct {
	adminv1.UnimplementedGamedataAdminServer
	sync.Once

	log *slog.Logger
	uc  *biz.GamedataUseCase

	itemListMsg *adminv1.GetItemListResponse
}

func NewGamedataAdmin(logger *slog.Logger, uc *biz.GamedataUseCase) *GamedataAdmin {
	a := &GamedataAdmin{
		log: logger.With("module", "player/gamedata/admin/service"),
		uc:  uc,
	}

	return a
}

func (s *GamedataAdmin) GetItemList(ctx context.Context, req *adminv1.GetItemListRequest) (*adminv1.GetItemListResponse, error) {
	s.Do(func() {
		items, packs := s.uc.GetItemList(ctx)
		s.itemListMsg = &adminv1.GetItemListResponse{
			Code:  http.StatusOK,
			Items: items,
			Packs: packs,
		}
	})

	return s.itemListMsg, nil
}
