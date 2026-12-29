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
			if !row.ValidCost() {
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

// ValidCost requires a one-to-one match between the source and spendable items.
func (row *HeroLevelSubDataGen) ValidCost() bool {
	if row == nil || row.LevelSubDataBaseGen == nil {
		return false
	}
	if row.CostCosts == nil {
		return len(row.Cost) == 0
	}
	items := row.CostCosts.ItemList()
	if len(items) != len(row.Cost) {
		return false
	}
	seen := make(map[int64]bool, len(items))
	for _, cost := range items {
		if cost == nil || cost.Data() == nil || cost.Data().ResourceItemDataGen == nil || cost.Data().ItemDataBaseGen == nil {
			return false
		}
		id := cost.Data().ID
		if seen[id] || GetResourceItemData(id) != cost.Data() || cost.Amount() <= 0 || row.Cost[id] != cost.Amount() {
			return false
		}
		seen[id] = true
	}
	return true
}
