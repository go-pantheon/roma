package gamedata

import (
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/pkg/util/maths/u64"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

var (
	EmptyItemPrizes = NewEmptyItemPrizes()
)

func TryNewItemPrizesList(itemSlice []map[int64]uint64) ([]*ItemPrizes, error) {
	ret := make([]*ItemPrizes, 0, len(itemSlice))

	for _, items := range itemSlice {
		if len(items) == 0 {
			continue
		}

		itemPrizes, err := TryNewItemPrizes(items)
		if err != nil {
			if errors.Is(err, zerrors.ErrEmptyPrize) {
				itemPrizes = EmptyItemPrizes
			} else {
				return nil, err
			}
		}

		ret = append(ret, itemPrizes)
	}

	return ret, nil
}

// ItemPrizes is a map of item id to item prize. It is built from game data and is immutable.
type ItemPrizes struct {
	items []*ItemPrize
}

func TryNewItemPrizes(itemAmounts map[int64]uint64) (*ItemPrizes, error) {
	if len(itemAmounts) == 0 {
		return EmptyItemPrizes, nil
	}

	items := make([]*ItemPrize, 0, len(itemAmounts))

	for itemId, amount := range itemAmounts {
		itemPrize, err := TryNewItemPrize(itemId, amount)
		if err != nil {
			return nil, err
		}

		items = append(items, itemPrize)
	}

	return NewItemPrizes(items...), nil
}

func NewEmptyItemPrizes() *ItemPrizes {
	return &ItemPrizes{
		items: make([]*ItemPrize, 0),
	}
}

func NewItemPrizes(items ...*ItemPrize) *ItemPrizes {
	return &ItemPrizes{
		items: items,
	}
}

func (item *ItemPrize) Validate() error {
	if item == nil || item.itemData == nil {
		return zerrors.ErrGameDataNotFound
	}
	data := item.itemData
	if data.ResourceItemDataGen == nil || data.ItemDataBaseGen == nil ||
		resourceItemDatas == nil || GetResourceItemData(data.ID) != data {
		return zerrors.ErrGameDataNotFound
	}
	if item.amount == 0 {
		return zerrors.ErrEmptyPrize
	}
	return nil
}

func (p *ItemPrizes) validate() error {
	if p == nil {
		return nil
	}
	for _, item := range p.items {
		if err := item.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (p *ItemPrizes) CloneWith(others ...*ItemPrizes) *ItemPrizes {
	groups := append([]*ItemPrizes{p}, others...)
	for _, group := range groups {
		if group.validate() != nil {
			return nil
		}
	}
	return mergeItems(groups)
}

func mergeItems(groups []*ItemPrizes) *ItemPrizes {
	if len(groups) == 0 {
		return nil
	}
	byID := make(map[int64]*ItemPrize)
	result := NewEmptyItemPrizes()
	for _, group := range groups {
		if group == nil {
			continue
		}
		for _, item := range group.items {
			id := item.itemData.ID
			if existing := byID[id]; existing != nil {
				existing.amount = u64.Add(existing.amount, item.amount)
				continue
			}
			prize := NewItemPrize(item.itemData, item.amount)
			byID[id] = prize
			result.items = append(result.items, prize)
		}
	}
	return result
}

func IsItemPrizesValid(p *ItemPrizes) bool {
	return p != nil && len(p.items) > 0
}

func (p *ItemPrizes) Items() []*ItemPrize {
	if p == nil {
		return nil
	}
	return clonePrizes(p.items)
}

func (p *ItemPrizes) IsEmpty() bool {
	return p == nil || len(p.items) == 0
}

type ItemPrize struct {
	itemData *ResourceItemData
	amount   uint64
}

func TryNewItemPrize(itemId int64, amount uint64) (*ItemPrize, error) {
	if amount == 0 {
		return nil, errors.Wrapf(zerrors.ErrEmptyPrize, "itemID=%d, amount=%d", itemId, amount)
	}

	if resourceItemDatas == nil {
		return nil, zerrors.ErrGameDataNotFound
	}
	itemData := GetResourceItemData(itemId)
	if itemData == nil {
		return nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "itemID=%d", itemId)
	}

	return NewItemPrize(itemData, amount), nil
}

func NewItemPrize(itemData *ResourceItemData, amount uint64) *ItemPrize {
	return &ItemPrize{
		itemData: itemData,
		amount:   amount,
	}
}

func (o *ItemPrize) Data() *ResourceItemData {
	return o.itemData
}

func (o *ItemPrize) Amount() uint64 {
	return o.amount
}
