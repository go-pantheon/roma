package gamedata

import "fmt"

type RechargeProductData struct {
	*RechargeProductDataGen
}

// Generated lookup maps keep only the last duplicate. Check the source list too.
func validateRechargeProducts() error {
	if rechargeProductDatas == nil {
		return fmt.Errorf("RechargeProduct table not loaded")
	}
	return validateResourceTable("RechargeProduct", rechargeProductDatas.List, rechargeProductDatas.Map, rechargeProductID)
}

func rechargeProductID(row *RechargeProductData) (int64, bool) {
	if row == nil || row.RechargeProductDataGen == nil || row.ProductDataBaseGen == nil {
		return 0, false
	}
	return row.ID, true
}
