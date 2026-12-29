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
	hero := ctx.User().HeroList().Heroes[cs.HeroId]
	if hero == nil {
		return &climsg.SCHeroLevelUpgrade{Code: climsg.SCHeroLevelUpgrade_ErrHeroNotExist}, nil
	}

	return uc.upgradeHero(ctx, hero, gamedata.GetHeroBaseData(hero.Id)), nil
}

func validHeroLevel(row *gamedata.HeroLevelSubDataGen, level int64) bool {
	if row == nil || row.LevelSubDataBaseGen == nil || row.Level != level || level <= 0 {
		return false
	}
	return len(row.Cost) == 0 || (row.CostCosts != nil && !row.CostCosts.IsEmpty())
}

func (uc *HeroUseCase) upgradeHero(ctx core.Context, hero *object.Hero, d *gamedata.HeroBaseData) *climsg.SCHeroLevelUpgrade {
	sc := &climsg.SCHeroLevelUpgrade{Code: climsg.SCHeroLevelUpgrade_ErrUnspecified}
	if d == nil || d.HeroBaseDataGen == nil || d.BaseDataBaseGen == nil || d.ID != hero.Id || d.Level <= 0 || hero.Level < d.Level {
		return sc
	}
	table := d.LevelData
	if table == nil || table.HeroLevelDataGen == nil || table.LevelDataBaseGen == nil || table.ID != d.Level {
		return sc
	}
	levels := table.SubDataMap
	if len(levels) != len(table.SubDataList) || !validHeroLevel(levels[hero.Level], hero.Level) {
		return sc
	}
	levelData, found := levels[hero.Level+1]
	if !found {
		for level := range levels {
			if level > hero.Level {
				return sc
			}
		}
		sc.Code = climsg.SCHeroLevelUpgrade_ErrMaxLevel
		return sc
	}
	if !validHeroLevel(levelData, hero.Level+1) {
		return sc
	}

	var notify func()
	if len(levelData.Cost) > 0 {
		if err := uc.storageDo.Recover(ctx); err != nil {
			uc.log.ErrorContext(ctx, "recover before hero upgrade failed", "uid", ctx.UID(), "error", err)
			return sc
		}
		var err error
		notify, err = uc.storageDo.Spend(ctx, levelData.CostCosts)
		if err != nil {
			sc.Code = climsg.SCHeroLevelUpgrade_ErrCostNotEnough
			return sc
		}
	}

	hero.Level = levelData.Level
	ctx.Changed(object.ModuleKey)
	if notify != nil {
		notify()
	}

	sc.Code = climsg.SCHeroLevelUpgrade_Succeeded
	sc.Hero = hero.EncodeClient()

	return sc
}
