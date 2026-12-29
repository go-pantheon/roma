package gamedata

import (
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

const (
	DefaultHeroLevel = 1
)

type HeroConstantData struct {
	*HeroConstantDataGen
}

func (d *HeroConstantData) validate() error {
	if d == nil || d.HeroConstantDataGen == nil || d.ConstantDataBaseGen == nil {
		return errors.WithMessage(zerrors.ErrGameDataNotFound, "HeroConstant is nil")
	}
	if len(d.HeroDataList) != len(d.Hero) {
		return errors.WithMessagef(
			zerrors.ErrGameDataNotFound,
			"File:%s HeroConstant hero count mismatch: declared=%d resolved=%d",
			d.Table(), len(d.Hero), len(d.HeroDataList),
		)
	}

	seen := make(map[int64]struct{}, len(d.Hero))
	for i, id := range d.Hero {
		hero := d.HeroDataList[i]
		if id <= 0 || hero == nil || hero.HeroBaseDataGen == nil || hero.BaseDataBaseGen == nil || hero.ID != id {
			return errors.WithMessagef(zerrors.ErrGameDataNotFound, "File:%s HeroConstant heroID=%d", d.Table(), id)
		}
		if heroBaseDatas == nil || GetHeroBaseData(id) != hero {
			return errors.WithMessagef(zerrors.ErrGameDataNotFound, "File:%s HeroConstant heroID=%d", d.Table(), id)
		}
		if _, exists := seen[id]; exists {
			return errors.Errorf("File:%s HeroConstant duplicate heroID=%d", d.Table(), id)
		}
		seen[id] = struct{}{}
	}
	return nil
}
