package gamedata

import "fmt"

// Generated lookup maps keep only the last duplicate. Check each source list too.
func validateResourceTables() error {
	if resourceItemDatas == nil {
		return fmt.Errorf("ResourceItem table not loaded")
	}
	if err := validateResourceTable("ResourceItem", resourceItemDatas.List, resourceItemDatas.Map, func(row *ResourceItemData) (int64, bool) {
		if row == nil || row.ResourceItemDataGen == nil || row.ItemDataBaseGen == nil {
			return 0, false
		}
		return row.ID, true
	}); err != nil {
		return err
	}

	if resourcePackDatas == nil {
		return fmt.Errorf("ResourcePack table not loaded")
	}
	if err := validateResourceTable("ResourcePack", resourcePackDatas.List, resourcePackDatas.Map, func(row *ResourcePackData) (int64, bool) {
		if row == nil || row.ResourcePackDataGen == nil || row.PackDataBaseGen == nil {
			return 0, false
		}
		return row.ID, true
	}); err != nil {
		return err
	}

	if resourceRadioDatas == nil {
		return fmt.Errorf("ResourceRadio table not loaded")
	}
	if err := validateResourceTable("ResourceRadio", resourceRadioDatas.List, resourceRadioDatas.Map, func(row *ResourceRadioData) (int64, bool) {
		if row == nil || row.ResourceRadioDataGen == nil || row.RadioDataBaseGen == nil {
			return 0, false
		}
		return row.ID, true
	}); err != nil {
		return err
	}

	return nil
}

func validateResourcePacks() error {
	for _, pack := range resourcePackDatas.List {
		if err := pack.validateDraw(); err != nil {
			return fmt.Errorf("ResourcePack ID=%d: %w", pack.ID, err)
		}
	}
	return nil
}

func validateResourceTable[T comparable](table string, list []T, index map[int64]T, idOf func(T) (int64, bool)) error {
	seen := make(map[int64]struct{}, len(list))
	for _, row := range list {
		id, ok := idOf(row)
		if !ok {
			return fmt.Errorf("%s contains nil entry", table)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%s duplicate ID=%d", table, id)
		}
		seen[id] = struct{}{}
	}
	for _, row := range list {
		id, _ := idOf(row)
		if index[id] != row {
			return fmt.Errorf("%s index mismatch ID=%d", table, id)
		}
	}
	return nil
}
