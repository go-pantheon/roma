package gamedata

import (
	"fmt"
	"maps"
	"math"
	"slices"
)

type RechargeProductData struct {
	*RechargeProductDataGen
}

// Generated lookup maps keep only the last duplicate. Check the source list too,
// then statically validate every product ID, ProductID, Price, and Prize against
// runtime bounds so poison or out-of-range recharge products cannot pass startup loading.
func validateRechargeProducts() error {
	if rechargeProductDatas == nil {
		return fmt.Errorf("RechargeProduct table not loaded")
	}
	if err := validateResourceTable("RechargeProduct", rechargeProductDatas.List, rechargeProductDatas.Map, rechargeProductID); err != nil {
		return err
	}
	for _, row := range rechargeProductDatas.List {
		if err := validateRechargeProduct(row, GetResourceItemData); err != nil {
			return err
		}
	}
	return nil
}

func validateRechargeProduct(row *RechargeProductData, lookupItem func(int64) *ResourceItemData) error {
	if row == nil || row.RechargeProductDataGen == nil || row.ProductDataBaseGen == nil {
		return fmt.Errorf("RechargeProduct contains nil entry")
	}
	if row.ID <= 0 {
		return fmt.Errorf("RechargeProduct ID=%d: non-positive ID", row.ID)
	}
	if row.ProductID == 0 || row.ProductID > math.MaxInt64 {
		return fmt.Errorf("RechargeProduct ID=%d: ProductID=%d out of range 1..%d", row.ID, row.ProductID, int64(math.MaxInt64))
	}
	if row.Price == 0 || row.Price > math.MaxInt64 {
		return fmt.Errorf("RechargeProduct ID=%d: Price=%d out of range 1..%d", row.ID, row.Price, int64(math.MaxInt64))
	}
	if len(row.Prize) == 0 {
		return fmt.Errorf("RechargeProduct ID=%d: empty prize", row.ID)
	}
	for _, itemID := range slices.Sorted(maps.Keys(row.Prize)) {
		if itemID <= 0 {
			return fmt.Errorf("RechargeProduct ID=%d: non-positive item ID=%d", row.ID, itemID)
		}
		item := lookupItem(itemID)
		if item == nil {
			return fmt.Errorf("RechargeProduct ID=%d: unknown item ID=%d", row.ID, itemID)
		}
		count := row.Prize[itemID]
		if count == 0 {
			return fmt.Errorf("RechargeProduct ID=%d: zero amount for item ID=%d", row.ID, itemID)
		}
		limit := item.Max()
		if count > limit {
			return fmt.Errorf("RechargeProduct ID=%d: item ID=%d amount=%d exceeds max=%d", row.ID, itemID, count, limit)
		}
	}
	return nil
}

func rechargeProductID(row *RechargeProductData) (int64, bool) {
	if row == nil || row.RechargeProductDataGen == nil || row.ProductDataBaseGen == nil {
		return 0, false
	}
	return row.ID, true
}
