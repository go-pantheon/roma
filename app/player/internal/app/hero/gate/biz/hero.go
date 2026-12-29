package biz

import (
	"fmt"
	"log/slog"
	"slices"

	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
)

func NewHeroUseCase(mgr *core.Manager, logger *slog.Logger,
	heroDo *domain.HeroDomain,
	storageDo *storagedo.StorageDomain,
) *HeroUseCase {
	uc := &HeroUseCase{
		log:       logger.With("module", "player/hero/gate/biz"),
		heroDo:    heroDo,
		storageDo: storageDo,
	}

	mgr.RegisterOnCreatedEvent(uc.onCreated)
	storageDo.OnItemsAdded(uc.onItemsAdded)

	return uc
}

type HeroUseCase struct {
	log       *slog.Logger
	heroDo    *domain.HeroDomain
	storageDo *storagedo.StorageDomain
}

func (uc *HeroUseCase) onCreated(ctx core.Context) error {
	for i, d := range gamedata.GetHeroConstantData().HeroDataList {
		if _, err := uc.heroDo.UnlockHero(ctx, d); err != nil {
			return fmt.Errorf("unlock initial hero at index %d for player %d: %w", i, ctx.UID(), err)
		}

		ctx.Changed(object.ModuleKey)
	}

	return nil
}

func (uc *HeroUseCase) onItemsAdded(ctx core.Context, itemIDs []int64) func() {
	if !slices.ContainsFunc(itemIDs, func(id int64) bool {
		item := gamedata.GetResourceItemData(id)
		return item != nil && item.Type == gamedata.ItemTypeHeroPiece
	}) {
		return nil
	}

	heroes := ctx.User().HeroList().Heroes
	var costs []func()
	msg := &climsg.SCPushHeroUnlock{}
	for _, d := range gamedata.GetHeroBaseDataList() {
		if heroes[d.ID] != nil || uc.storageDo.CanCost(ctx, d.CostCosts) != nil {
			continue
		}
		hero, notify, err := uc.unlockHero(ctx, d)
		if err != nil {
			uc.log.ErrorContext(ctx, "unlock hero failed", "hero", d.ID, "error", err)
			continue
		}
		if notify != nil {
			costs = append(costs, notify)
		}
		msg.Heroes = append(msg.Heroes, hero.EncodeClient())
	}
	if len(msg.Heroes) == 0 {
		return nil
	}

	// Storage publishes the addition first, then each debit and the unlocks.
	return func() {
		for _, notify := range costs {
			notify()
		}
		_ = ctx.Push(int32(climod.ModuleID_Hero), int32(cliseq.HeroSeq_PushHeroUnlock), ctx.UID(), msg)
	}
}

func (uc *HeroUseCase) unlockHero(ctx core.Context, d *gamedata.HeroBaseData) (*object.Hero, func(), error) {
	hero, err := uc.heroDo.PrepareUnlockHero(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	notify, err := uc.storageDo.Spend(ctx, d.CostCosts)
	if err != nil {
		return nil, nil, err
	}

	uc.heroDo.InstallHero(ctx, hero)
	ctx.Changed(object.ModuleKey)
	return hero, notify, nil
}

func (uc *HeroUseCase) HeroLevelUpgrade(ctx core.Context, cs *climsg.CSHeroLevelUpgrade) (*climsg.SCHeroLevelUpgrade, error) {
	sc := &climsg.SCHeroLevelUpgrade{}

	var hero *object.Hero
	if hero = ctx.User().HeroList().Heroes[cs.HeroId]; hero == nil {
		sc.Code = climsg.SCHeroLevelUpgrade_ErrHeroNotExist
		return sc, nil
	}

	heroData := gamedata.GetHeroBaseData(hero.Id)
	if heroData == nil {
		sc.Code = climsg.SCHeroLevelUpgrade_ErrHeroNotExist
		return sc, nil
	}

	levelData := heroData.LevelData.SubDataMap[hero.Level+1]
	if levelData == nil {
		sc.Code = climsg.SCHeroLevelUpgrade_ErrMaxLevel
		return sc, nil
	}

	var notify func()
	if len(levelData.Cost) > 0 {
		if err := uc.storageDo.Recover(ctx); err != nil {
			uc.log.ErrorContext(ctx, "recover before hero upgrade failed", "uid", ctx.UID(), "error", err)
			sc.Code = climsg.SCHeroLevelUpgrade_ErrUnspecified
			return sc, nil
		}
		var err error
		notify, err = uc.storageDo.Spend(ctx, levelData.CostCosts)
		if err != nil {
			sc.Code = climsg.SCHeroLevelUpgrade_ErrCostNotEnough
			return sc, nil
		}
	}

	hero.Level = levelData.Level
	ctx.Changed(object.ModuleKey)
	if notify != nil {
		notify()
	}

	sc.Code = climsg.SCHeroLevelUpgrade_Succeeded
	sc.Hero = hero.EncodeClient()

	return sc, nil
}
