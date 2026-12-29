package gamedata

import (
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/pkg/util/maths/u64"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

// PackPrizes is a map of pack id to pack prize. It is built from game data and is immutable.
type PackPrizes struct {
	packs    map[int64]*PackPrize
	packList []*PackPrize
}

func TryNewPackPrizes(packs map[int64]uint64) (*PackPrizes, error) {
	if len(packs) == 0 {
		return &PackPrizes{
			packs:    make(map[int64]*PackPrize),
			packList: make([]*PackPrize, 0),
		}, nil
	}

	packDatas := make(map[int64]*PackPrize, len(packs))
	packList := make([]*PackPrize, 0, len(packs))

	for packId, amount := range packs {
		packPrize, err := TryNewPackPrize(packId, amount)
		if err != nil {
			return nil, err
		}

		packDatas[packId] = packPrize
		packList = append(packList, packPrize)
	}

	return &PackPrizes{
		packs:    packDatas,
		packList: packList,
	}, nil
}

func (pack *PackPrize) Validate() error {
	if pack == nil || pack.packData == nil {
		return zerrors.ErrGameDataNotFound
	}
	data := pack.packData
	if data.ResourcePackDataGen == nil || data.PackDataBaseGen == nil ||
		resourcePackDatas == nil || GetResourcePackData(data.ID) != data {
		return zerrors.ErrGameDataNotFound
	}
	if pack.amount == 0 {
		return zerrors.ErrEmptyPrize
	}
	return nil
}

func (p *PackPrizes) validate() error {
	if p == nil {
		return nil
	}
	if len(p.packList) != len(p.packs) {
		return zerrors.ErrGameDataNotFound
	}
	seen := make(map[int64]bool, len(p.packList))
	for _, pack := range p.packList {
		if err := pack.Validate(); err != nil {
			return err
		}
		data := pack.packData

		if seen[data.ID] || p.packs[data.ID] != pack {
			return zerrors.ErrGameDataNotFound
		}
		seen[data.ID] = true
	}
	return nil
}

func (p *PackPrizes) CloneWith(others ...*PackPrizes) *PackPrizes {
	groups := append([]*PackPrizes{p}, others...)
	for _, group := range groups {
		if group.validate() != nil {
			return nil
		}
	}
	return mergePacks(groups)
}

func mergePacks(groups []*PackPrizes) *PackPrizes {
	if len(groups) == 0 {
		return nil
	}
	result := &PackPrizes{packs: make(map[int64]*PackPrize)}
	for _, group := range groups {
		if group == nil {
			continue
		}
		for _, pack := range group.packList {
			id := pack.packData.ID
			if existing := result.packs[id]; existing != nil {
				existing.amount = u64.Add(existing.amount, pack.amount)
				continue
			}
			prize := NewPackPrize(pack.packData, pack.amount)
			result.packs[id] = prize
			result.packList = append(result.packList, prize)
		}
	}
	return result
}

func IsPackPrizesValid(p *PackPrizes) bool {
	return p != nil && len(p.packList) > 0
}

func (p *PackPrizes) Packs() []*PackPrize {
	if p == nil {
		return nil
	}
	return clonePrizes(p.packList)
}

func (p *PackPrizes) IsEmpty() bool {
	return p == nil || len(p.packs) == 0
}

type PackPrize struct {
	packData *ResourcePackData
	amount   uint64
}

func TryNewPackPrize(packId int64, amount uint64) (*PackPrize, error) {
	if amount == 0 {
		return nil, errors.Wrapf(zerrors.ErrEmptyPrize, "packID=%d, amount=%d", packId, amount)
	}

	if resourcePackDatas == nil {
		return nil, zerrors.ErrGameDataNotFound
	}
	packData := GetResourcePackData(packId)
	if packData == nil {
		return nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "packID=%d", packId)
	}

	return NewPackPrize(packData, amount), nil
}

func NewPackPrize(packData *ResourcePackData, amount uint64) *PackPrize {
	return &PackPrize{
		packData: packData,
		amount:   amount,
	}
}

func (p *PackPrize) Data() *ResourcePackData {
	return p.packData
}

func (p *PackPrize) Amount() uint64 {
	return p.amount
}
