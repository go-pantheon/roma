package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type HeroService struct {
	climsg.UnimplementedHeroServiceServer

	uc  *biz.HeroUseCase
	log *slog.Logger
}

func NewHeroService(logger *slog.Logger, uc *biz.HeroUseCase) climsg.HeroServiceServer {
	return &HeroService{
		log: logger.With("module", "player/hero/gate/service"),
		uc:  uc,
	}
}

func (s *HeroService) HeroLevelUpgrade(ctx context.Context, cs *climsg.CSHeroLevelUpgrade) (*climsg.SCHeroLevelUpgrade, error) {
	return s.uc.HeroLevelUpgrade(ctx.(core.Context), cs)
}
