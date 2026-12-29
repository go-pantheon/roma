package gamedata

import "fmt"

type HeroLevelData struct {
	*HeroLevelDataGen
}

// Generated lookup maps keep only the last duplicate. Check the source lists too.
func validateHeroLevels() error {
	for _, table := range GetHeroLevelDataList() {
		if table.ID <= 0 || GetHeroLevelData(table.ID) != table {
			return fmt.Errorf("HeroLevel invalid or duplicate ID=%d", table.ID)
		}
		for _, row := range table.SubDataList {
			if row.Level <= 0 || table.SubDataMap[row.Level] != row {
				return fmt.Errorf("HeroLevel ID=%d invalid or duplicate Level=%d", table.ID, row.Level)
			}
			if len(row.Cost) > 0 && (row.CostCosts == nil || row.CostCosts.IsEmpty()) {
				return fmt.Errorf("HeroLevel ID=%d Level=%d missing costs", table.ID, row.Level)
			}
		}
	}
	for _, hero := range GetHeroBaseDataList() {
		if hero.ID <= 0 || GetHeroBaseData(hero.ID) != hero {
			return fmt.Errorf("HeroBase invalid or duplicate heroID=%d", hero.ID)
		}
		table := hero.LevelData
		if table == nil || table.ID != hero.Level || table.SubDataMap[hero.Level] == nil {
			return fmt.Errorf("HeroBase heroID=%d missing HeroLevel ID=%d or starting level", hero.ID, hero.Level)
		}
		for level := range table.SubDataMap {
			if level > hero.Level && table.SubDataMap[level-1] == nil {
				return fmt.Errorf("HeroBase heroID=%d HeroLevel ID=%d missing Level=%d", hero.ID, table.ID, level-1)
			}
		}
	}
	return nil
}
