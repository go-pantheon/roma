package biz

import (
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func copyUpgradeData() *gamedata.HeroBaseData {
	base := *gamedata.GetHeroBaseData(testHeroID).HeroBaseDataGen
	table := *base.LevelData.HeroLevelDataGen
	source := *table.LevelDataBaseGen
	table.LevelDataBaseGen = &source
	table.SubDataList = nil
	table.SubDataMap = make(map[int64]*gamedata.HeroLevelSubDataGen)
	for _, original := range base.LevelData.SubDataList {
		row := *original
		data := *row.LevelSubDataBaseGen
		row.LevelSubDataBaseGen = &data
		table.SubDataList = append(table.SubDataList, &row)
		table.SubDataMap[row.Level] = &row
	}
	base.LevelData = &gamedata.HeroLevelData{HeroLevelDataGen: &table}
	return &gamedata.HeroBaseData{HeroBaseDataGen: &base}
}

func TestHeroLevelUpgradeGuard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		level int64
		edit  func(*gamedata.HeroBaseData)
		want  climsg.SCHeroLevelUpgrade_Code
	}{
		{"max level", 3, nil, climsg.SCHeroLevelUpgrade_ErrMaxLevel},
		{"before initial", 0, nil, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"unknown current", 4, nil, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"missing table", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData = nil
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"wrong table", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.ID = 99999
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"missing current", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[1] = nil
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"wrong current", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[1].Level = 2
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"gap", 1, func(d *gamedata.HeroBaseData) {
			delete(d.LevelData.SubDataMap, 2)
			d.LevelData.SubDataList = []*gamedata.HeroLevelSubDataGen{d.LevelData.SubDataMap[1], d.LevelData.SubDataMap[3]}
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"nil next", 2, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[3] = nil
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"wrong next", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[2].Level = 3
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"missing intermediate before max", 3, func(d *gamedata.HeroBaseData) {
			delete(d.LevelData.SubDataMap, 2)
			d.LevelData.SubDataList = []*gamedata.HeroLevelSubDataGen{d.LevelData.SubDataMap[1], d.LevelData.SubDataMap[3]}
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"partial costs", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[2].CostCosts = gamedata.NewCosts(gamedata.NewItemCost(gamedata.GetResourceItemData(3), 20))
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"wrong costs", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[2].CostCosts = d.LevelData.SubDataMap[3].CostCosts
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"duplicate costs", 1, func(d *gamedata.HeroBaseData) {
			item := gamedata.NewItemCost(gamedata.GetResourceItemData(4), 2)
			d.LevelData.SubDataMap[2].CostCosts = gamedata.NewCosts(item, item)
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"missing costs", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[2].CostCosts = nil
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"empty costs", 1, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[2].CostCosts = gamedata.NewCosts()
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
		{"invalid final costs", 3, func(d *gamedata.HeroBaseData) {
			d.LevelData.SubDataMap[3].CostCosts = nil
		}, climsg.SCHeroLevelUpgrade_ErrUnspecified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, uc, store := newHeroUpgradeEnv(t, testUpgradeSteakCost, testUpgradePieceCost)
			reply := new(unlockRecordingResponder)
			err := m.Execute(t.Context(), testHeroUID, reply, func(c life.Context) error {
				ctx := c.(core.Context)
				hero := ctx.User().HeroList().Heroes[testHeroID]
				hero.Level = tc.level
				before := ctx.User().Storage().EncodeClient().Items
				var sc *climsg.SCHeroLevelUpgrade
				if tc.edit == nil {
					var err error
					sc, err = uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
					if err != nil {
						return err
					}
				} else {
					d := copyUpgradeData()
					tc.edit(d)
					sc = uc.upgradeHero(ctx, hero, d)
				}
				assert.Equal(t, tc.want, sc.Code)
				assert.Nil(t, sc.Hero)
				assert.Equal(t, tc.level, hero.Level)
				assert.Equal(t, before, ctx.User().Storage().EncodeClient().Items)
				dirty, immediate := ctx.Changes()
				assert.False(t, dirty)
				assert.False(t, immediate)
				return nil
			})
			require.NoError(t, err)
			require.Empty(t, reply.snapshot())
			require.Zero(t, store.saveCount())
		})
	}
}
