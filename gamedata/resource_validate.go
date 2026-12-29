package gamedata

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-pantheon/roma/pkg/util/maths/u64"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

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
		if err := validatePackStaticOutcome(pack); err != nil {
			return fmt.Errorf("ResourcePack ID=%d: %w", pack.ID, err)
		}
	}
	return nil
}

type staticBounds struct {
	totals     map[int64]uint64
	canProduce bool
}

func newStaticBounds() *staticBounds {
	return &staticBounds{
		totals: make(map[int64]uint64),
	}
}

func (b *staticBounds) clone() *staticBounds {
	return &staticBounds{
		totals:     maps.Clone(b.totals),
		canProduce: b.canProduce,
	}
}

func (b *staticBounds) addAmount(item *ResourceItemData, perDraw, draws uint64) error {
	if item == nil {
		return zerrors.ErrGameDataNotFound
	}
	if perDraw == 0 || draws == 0 {
		return nil
	}
	id, limit := item.ID, item.Max()
	cur := b.totals[id]
	if cur > limit || perDraw > (limit-cur)/draws {
		return fmt.Errorf("pack prize for item %d exceeds max %d", id, limit)
	}
	b.totals[id] = cur + perDraw*draws
	return nil
}

func (b *staticBounds) addItems(prizes *ItemPrizes) error {
	if prizes == nil || len(prizes.items) == 0 {
		return nil
	}
	items := slices.Clone(prizes.items)
	for _, prize := range items {
		if err := prize.Validate(); err != nil {
			return err
		}
	}
	slices.SortFunc(items, func(a, c *ItemPrize) int {
		return cmp.Compare(a.Data().ID, c.Data().ID)
	})
	for _, prize := range items {
		if err := b.addAmount(prize.Data(), prize.Amount(), 1); err != nil {
			return err
		}
		b.canProduce = true
	}
	return nil
}

func (b *staticBounds) addRadios(radios *RadioPrizes) error {
	if radios == nil || len(radios.radioList) == 0 {
		return nil
	}
	list := slices.Clone(radios.radioList)
	for _, r := range list {
		if r == nil || r.Data() == nil || r.Data().ResourceRadioDataGen == nil || r.Data().RadioDataBaseGen == nil {
			return zerrors.ErrGameDataNotFound
		}
		if r.Amount() == 0 {
			return zerrors.ErrEmptyPrize
		}
	}
	slices.SortFunc(list, func(a, c *RadioPrize) int {
		return cmp.Compare(a.Data().ID, c.Data().ID)
	})
	for _, r := range list {
		minPerItem, canProduce, err := radioGuaranteedBounds(r.Data())
		if err != nil {
			return err
		}
		if canProduce {
			b.canProduce = true
		}
		for _, id := range slices.Sorted(maps.Keys(minPerItem)) {
			if err := b.addAmount(GetResourceItemData(id), minPerItem[id], r.Amount()); err != nil {
				return err
			}
		}
	}
	return nil
}

func radioGuaranteedBounds(d *ResourceRadioData) (map[int64]uint64, bool, error) {
	if d == nil || d.ResourceRadioDataGen == nil || d.RadioDataBaseGen == nil {
		return nil, false, zerrors.ErrGameDataNotFound
	}
	if len(d.GroupWeights) != len(d.GroupItemsItemPrizesList) {
		return nil, false, fmt.Errorf("radio %d group length does not match weights", d.ID)
	}

	var (
		minPerItem map[int64]uint64
		reachable  bool
		canProduce bool
	)
	for i, items := range d.GroupItemsItemPrizesList {
		if d.GroupWeights[i] == 0 {
			continue
		}
		groupTotals, err := sumItemPrizesSaturated(items)
		if err != nil {
			return nil, false, err
		}
		if len(groupTotals) > 0 {
			canProduce = true
		}
		if !reachable {
			reachable = true
			minPerItem = groupTotals
			continue
		}
		for id, cur := range minPerItem {
			next, ok := groupTotals[id]
			if !ok {
				delete(minPerItem, id)
				continue
			}
			if next < cur {
				minPerItem[id] = next
			}
		}
	}
	if !reachable {
		return nil, false, fmt.Errorf("radio %d group weight sum must be positive", d.ID)
	}
	return minPerItem, canProduce, nil
}

func sumItemPrizesSaturated(prizes *ItemPrizes) (map[int64]uint64, error) {
	totals := make(map[int64]uint64)
	if prizes == nil {
		return totals, nil
	}
	for _, prize := range prizes.items {
		if err := prize.Validate(); err != nil {
			return nil, err
		}
		id := prize.Data().ID
		totals[id] = u64.Add(totals[id], prize.Amount())
	}
	return totals, nil
}

func validatePackStaticOutcome(pack *ResourcePackData) error {
	if pack == nil || pack.ResourcePackDataGen == nil || pack.PackDataBaseGen == nil {
		return zerrors.ErrGameDataNotFound
	}

	base := newStaticBounds()
	if err := base.addItems(pack.ItemsItemPrizes); err != nil {
		return err
	}
	if err := base.addRadios(pack.RadiosRadioPrizes); err != nil {
		return err
	}

	n := len(pack.GroupItemsItemPrizesList)
	if n == 0 {
		if !base.canProduce {
			return zerrors.ErrEmptyPrize
		}
		return nil
	}
	if len(pack.GroupWeight) != n || len(pack.GroupRadiosRadioPrizesList) != n {
		return errors.New("pack group lengths do not match weights")
	}

	var (
		reachable bool
		firstErr  error
	)
	for i := range n {
		if pack.GroupWeight[i] == 0 {
			continue
		}
		reachable = true
		branch := base.clone()
		err := branch.addItems(pack.GroupItemsItemPrizesList[i])
		if err == nil {
			err = branch.addRadios(pack.GroupRadiosRadioPrizesList[i])
		}
		if err == nil && !branch.canProduce {
			err = zerrors.ErrEmptyPrize
		}
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if !reachable {
		return errors.New("group weight sum must be positive")
	}
	return firstErr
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
