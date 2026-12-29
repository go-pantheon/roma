package gamedata

import (
	"errors"
	"fmt"

	"github.com/go-pantheon/roma/pkg/util/maths/u64"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

type ResourcePackData struct {
	*ResourcePackDataGen
}

func (d *ResourcePackData) Max() uint64 {
	if d.ResourcePackDataGen.Max == 0 {
		return DefaultMaxAmount
	}

	return u64.Min(d.ResourcePackDataGen.Max, DefaultMaxAmount)
}

func (d *ResourcePackData) Rand() *ItemPrizes {
	prizes, _, _ := d.Draw()
	return prizes
}

// Draw returns the zero-based pack group, or -1 for a fixed pack or a failed draw.
func (d *ResourcePackData) Draw() (*ItemPrizes, int64, error) {
	return d.draw((*GroupWeights).Rand)
}

func (d *ResourcePackData) draw(pick func(*GroupWeights) int64) (*ItemPrizes, int64, error) {
	if err := d.validateDraw(); err != nil {
		return nil, -1, err
	}
	totals := make(drawTotals)
	if err := totals.add(d.ItemsItemPrizes); err != nil {
		return nil, -1, err
	}
	if err := d.RadiosRadioPrizes.drawInto(totals, pick); err != nil {
		return nil, -1, err
	}
	index := int64(-1)
	if len(d.GroupItemsItemPrizesList) > 0 {
		index = pick(d.GroupWeightGroupWeights)
		if err := totals.addGroup(d.GroupItemsItemPrizesList, index); err != nil {
			return nil, -1, err
		}
		if err := d.GroupRadiosRadioPrizesList[index].drawInto(totals, pick); err != nil {
			return nil, -1, err
		}
	}
	if len(totals) == 0 {
		return nil, -1, zerrors.ErrEmptyPrize
	}
	prizes, err := TryNewItemPrizes(totals)
	if err != nil {
		return nil, -1, err
	}
	return prizes, index, nil
}

func (d *ResourcePackData) validateDraw() error {
	if d == nil || d.ResourcePackDataGen == nil {
		return zerrors.ErrGameDataNotFound
	}
	remaining, err := d.RadiosRadioPrizes.validateDraw(maxRadioDraws)
	if err != nil {
		return err
	}
	n := len(d.GroupItemsItemPrizesList)
	weights := d.GroupWeightGroupWeights
	if n == 0 && len(d.GroupRadiosRadioPrizesList) == 0 && (weights == nil || weights.matches(1)) {
		return nil
	}
	if !weights.matches(n) || len(d.GroupRadiosRadioPrizesList) != n {
		return errors.New("pack group lengths do not match weights")
	}
	for i, items := range d.GroupItemsItemPrizesList {
		if items == nil || d.GroupRadiosRadioPrizesList[i] == nil {
			return zerrors.ErrGameDataNotFound
		}
		if err := items.validate(); err != nil {
			return err
		}
		if _, err := d.GroupRadiosRadioPrizesList[i].validateDraw(remaining); err != nil {
			return err
		}
	}
	return nil
}

// Unlike ordinary grants, a pack must fit in full before any inventory changes.
type drawTotals map[int64]uint64

func (t drawTotals) addGroup(groups []*ItemPrizes, index int64) error {
	if index < 0 || index >= int64(len(groups)) {
		return fmt.Errorf("prize group index %d out of range", index)
	}
	return t.add(groups[index])
}

func (t drawTotals) add(prizes *ItemPrizes) error {
	if prizes == nil {
		return nil
	}
	for _, prize := range prizes.items {
		if err := prize.Validate(); err != nil {
			return err
		}
		id, limit := prize.Data().ID, prize.Data().Max()
		if prize.Amount() > limit-t[id] {
			return fmt.Errorf("pack prize for item %d exceeds max %d", id, limit)
		}
		t[id] += prize.Amount()
	}
	return nil
}
