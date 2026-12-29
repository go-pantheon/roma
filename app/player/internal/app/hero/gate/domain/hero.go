package domain

import (
	"log/slog"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

type HeroDomain struct {
	log *slog.Logger
}

func NewHeroDomain(logger *slog.Logger) *HeroDomain {
	return &HeroDomain{
		log: logger.With("module", "player/hero/gate/domain"),
	}
}

func (do *HeroDomain) PrepareUnlockHero(ctx core.Context, d *gamedata.HeroBaseData) (*object.Hero, error) {
	if d == nil {
		return nil, errors.Wrap(zerrors.ErrGameDataNotFound, "hero base data is nil")
	}

	if ctx.User().HeroList().Heroes[d.ID] != nil {
		return nil, errors.Errorf("hero already unlocked. id=%d", d.ID)
	}

	hero, err := object.NewHero(d.ID)
	if err != nil {
		return nil, err
	}

	hero.Level = d.Level

	return hero, nil
}

func (do *HeroDomain) InstallHero(ctx core.Context, hero *object.Hero) {
	if hero == nil {
		return
	}

	ctx.User().HeroList().Heroes[hero.Id] = hero
}

func (do *HeroDomain) UnlockHero(ctx core.Context, d *gamedata.HeroBaseData) (*object.Hero, error) {
	hero, err := do.PrepareUnlockHero(ctx, d)
	if err != nil {
		return nil, err
	}

	do.InstallHero(ctx, hero)

	return hero, nil
}
