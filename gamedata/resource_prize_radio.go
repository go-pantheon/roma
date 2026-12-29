package gamedata

import (
	"slices"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

var (
	EmptyRadioPrizes = NewEmptyRadioPrizes()
)

func TryNewRadioPrizesList(radioSlice []map[int64]uint64) ([]*RadioPrizes, error) {
	ret := make([]*RadioPrizes, len(radioSlice))
	for i, radios := range radioSlice {
		radioPrizes, err := TryNewRadioPrizes(radios)
		if err != nil {
			return nil, err
		}
		ret[i] = radioPrizes
	}

	return ret, nil
}

// RadioPrizes is a map of radio id to radio prize. It is built from game data and is immutable.
type RadioPrizes struct {
	radios    map[int64]*RadioPrize
	radioList []*RadioPrize
}

func NewEmptyRadioPrizes() *RadioPrizes {
	return &RadioPrizes{
		radios: make(map[int64]*RadioPrize),
	}
}

func TryNewRadioPrizes(radios map[int64]uint64) (*RadioPrizes, error) {
	if len(radios) == 0 {
		return &RadioPrizes{
			radios:    make(map[int64]*RadioPrize),
			radioList: make([]*RadioPrize, 0),
		}, nil
	}

	radioDatas := make(map[int64]*RadioPrize, len(radios))
	radioList := make([]*RadioPrize, 0, len(radios))

	for radioId, amount := range radios {
		radioPrize, err := TryNewRadioPrize(radioId, amount)
		if err != nil {
			return nil, err
		}

		radioDatas[radioId] = radioPrize
		radioList = append(radioList, radioPrize)
	}

	return &RadioPrizes{
		radios:    radioDatas,
		radioList: radioList,
	}, nil
}

func (p *RadioPrizes) CloneWith(others ...*RadioPrizes) *RadioPrizes {
	if len(others) == 0 {
		return p
	}

	ret := &RadioPrizes{
		radios: make(map[int64]*RadioPrize),
	}

	// clone current packs
	for radioId, radioPrize := range p.radios {
		if radioPrize == nil || radioPrize.radioData == nil || radioPrize.amount == 0 {
			continue
		}

		ret.radios[radioId] = NewRadioPrize(radioPrize.radioData, radioPrize.amount)
	}

	for _, other := range others {
		if other == nil {
			continue
		}

		for radioId, radioPrize := range other.radios {
			if radioPrize == nil || radioPrize.radioData == nil || radioPrize.amount == 0 {
				continue
			}

			if _, ok := ret.radios[radioId]; ok {
				ret.radios[radioId].amount += radioPrize.amount
			} else {
				ret.radios[radioId] = NewRadioPrize(radioPrize.radioData, radioPrize.amount)
			}
		}
	}

	return ret
}

const maxRadioDraws = 100

func (rs *RadioPrizes) Rand() *ItemPrizes {
	totals := make(drawTotals)
	if _, err := rs.validateDraw(maxRadioDraws); err != nil || rs.drawInto(totals, (*GroupWeights).Rand) != nil {
		return nil
	}
	prizes, _ := TryNewItemPrizes(totals)
	return prizes
}

func (rs *RadioPrizes) validateDraw(remaining uint64) (uint64, error) {
	if rs == nil {
		return remaining, nil
	}
	if len(rs.radioList) != len(rs.radios) {
		return 0, zerrors.ErrGameDataNotFound
	}
	for _, r := range rs.radioList {
		if r == nil || r.radioData == nil || r.radioData.ResourceRadioDataGen == nil ||
			r.radioData.RadioDataBaseGen == nil || rs.radios[r.radioData.ID] != r {
			return 0, zerrors.ErrGameDataNotFound
		}
		if r.amount == 0 {
			return 0, zerrors.ErrEmptyPrize
		}
		if r.amount > remaining {
			return 0, errors.Errorf("radio draws exceed limit %d", maxRadioDraws)
		}
		remaining -= r.amount
		d := r.radioData
		if !d.GroupWeightsGroupWeights.matches(len(d.GroupItemsItemPrizesList)) {
			return 0, errors.Errorf("radio %d group length does not match weights", d.ID)
		}
		for _, items := range d.GroupItemsItemPrizesList {
			if items == nil {
				return 0, zerrors.ErrGameDataNotFound
			}
			if err := items.validate(); err != nil {
				return 0, err
			}
		}
	}
	return remaining, nil
}

func (rs *RadioPrizes) drawInto(totals drawTotals, pick func(*GroupWeights) int64) error {
	if rs == nil {
		return nil
	}
	for _, r := range rs.radioList {
		d := r.radioData
		for range r.amount {
			index := pick(d.GroupWeightsGroupWeights)
			if err := totals.addGroup(d.GroupItemsItemPrizesList, index); err != nil {
				return err
			}
		}
	}
	return nil
}

func IsRadioPrizesValid(p *RadioPrizes) bool {
	return p != nil && len(p.radios) > 0
}

func (p *RadioPrizes) Radios() []*RadioPrize {
	return slices.Clone(p.radioList)
}

func (p *RadioPrizes) IsEmpty() bool {
	return len(p.radios) == 0
}

type RadioPrize struct {
	radioData *ResourceRadioData
	amount    uint64
}

func TryNewRadioPrize(radioId int64, amount uint64) (*RadioPrize, error) {
	if amount == 0 {
		return nil, errors.Wrapf(zerrors.ErrEmptyPrize, "radioID=%d, amount=%d", radioId, amount)
	}

	if resourceRadioDatas == nil {
		return nil, zerrors.ErrGameDataNotFound
	}
	radioData := GetResourceRadioData(radioId)
	if radioData == nil {
		return nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "radioID=%d", radioId)
	}

	return NewRadioPrize(radioData, amount), nil
}

func NewRadioPrize(radioData *ResourceRadioData, amount uint64) *RadioPrize {
	return &RadioPrize{
		radioData: radioData,
		amount:    amount,
	}
}

func (p *RadioPrize) Data() *ResourceRadioData {
	return p.radioData
}

func (p *RadioPrize) Amount() uint64 {
	return p.amount
}
