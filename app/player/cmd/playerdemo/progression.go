package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"

	"github.com/go-pantheon/roma/gamedata"
)

type progressionWarning struct {
	heroID  int64
	fromLvl int64
	toLvl   int64
	itemID  int64
	need    uint64
	limit   uint64
}

func runCheckProgression(out io.Writer) error {
	warnings := collectProgressionWarnings(gamedata.GetHeroBaseDataList())
	return writeProgressionWarnings(out, warnings)
}

func collectProgressionWarnings(heroes []*gamedata.HeroBaseData) []progressionWarning {
	var warnings []progressionWarning
	for _, hero := range heroes {
		if hero == nil || hero.HeroBaseDataGen == nil || hero.BaseDataBaseGen == nil ||
			hero.LevelData == nil || hero.LevelData.HeroLevelDataGen == nil {
			continue
		}
		for _, row := range hero.LevelData.SubDataList {
			if row == nil || row.LevelSubDataBaseGen == nil || row.Level <= hero.Level || row.CostCosts == nil {
				continue
			}
			for _, cost := range row.CostCosts.ItemList() {
				if cost == nil || cost.Data() == nil ||
					cost.Data().ResourceItemDataGen == nil || cost.Data().ItemDataBaseGen == nil {
					continue
				}
				need := cost.Amount()
				limit := cost.Data().Max()
				if need > limit {
					warnings = append(warnings, progressionWarning{
						heroID:  hero.ID,
						fromLvl: row.Level - 1,
						toLvl:   row.Level,
						itemID:  cost.Data().ID,
						need:    need,
						limit:   limit,
					})
				}
			}
		}
	}
	slices.SortStableFunc(warnings, func(a, b progressionWarning) int {
		return cmp.Or(
			cmp.Compare(a.heroID, b.heroID),
			cmp.Compare(a.toLvl, b.toLvl),
			cmp.Compare(a.itemID, b.itemID),
		)
	})
	return warnings
}

func writeProgressionWarnings(out io.Writer, warnings []progressionWarning) error {
	for _, w := range warnings {
		if _, err := fmt.Fprintf(
			out,
			"升级材料上限不足 hero=%d from=%d to=%d item=%d need=%d max=%d\n",
			w.heroID, w.fromLvl, w.toLvl, w.itemID, w.need, w.limit,
		); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "PROGRESSION WARNINGS %d\n", len(warnings))
	return err
}
