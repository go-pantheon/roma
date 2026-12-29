package domain

import (
	"slices"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	adv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/pkg/errors"
)

type WithAddArg func(o *addArg)

type addArg struct {
	items        []*gamedata.ItemPrize
	packs        []*gamedata.PackPrize
	prizeBatches [][]*gamedata.Prizes
	itemSource   adv1.ItemSource
	silent       bool
}

func WithItems(items ...*gamedata.ItemPrize) WithAddArg {
	return func(o *addArg) {
		o.items = slices.Clone(items)
	}
}

func WithPacks(packs ...*gamedata.PackPrize) WithAddArg {
	return func(o *addArg) {
		o.packs = slices.Clone(packs)
	}
}

func WithPrizes(prizes ...*gamedata.Prizes) WithAddArg {
	return func(o *addArg) {
		o.prizeBatches = append(o.prizeBatches, slices.Clone(prizes))
	}
}

func WithItemSource(itemSource adv1.ItemSource) WithAddArg {
	return func(o *addArg) {
		o.itemSource = itemSource
	}
}

func WithSilent(silent bool) WithAddArg {
	return func(o *addArg) {
		o.silent = silent
	}
}

func (do *StorageDomain) validateAdd(arg *addArg) error {
	for _, batch := range arg.prizeBatches {
		if err := do.CanAddPrizes(batch...); err != nil {
			return err
		}
	}

	if len(arg.items) > 0 {
		if err := do.CanAddItemPrizes(arg.items...); err != nil {
			return err
		}
	}

	if len(arg.packs) > 0 {
		return do.CanAddPackPrizes(arg.packs...)
	}
	return nil
}

func (do *StorageDomain) Add(ctx core.Context, opts ...WithAddArg) error {
	arg := &addArg{}
	for _, opt := range opts {
		opt(arg)
	}

	// Only WithPrizes makes the entire request conditional on validation before recovery.
	validationErr := do.validateAdd(arg)
	if validationErr != nil && len(arg.prizeBatches) > 0 {
		return validationErr
	}
	if err := do.Recover(ctx); err != nil {
		do.log.ErrorContext(ctx, "recover failed before add", "uid", ctx.UID(), "error", err)
		return err
	}
	if validationErr != nil {
		return validationErr
	}

	if len(arg.prizeBatches) == 0 && len(arg.items) == 0 && len(arg.packs) == 0 {
		return nil
	}

	updateInfo := object.NewUpdateInfo(ctx.Now(), object.UpdateTypeAdd)

	for _, batch := range arg.prizeBatches {
		if up, err := do.addPrizes(ctx, batch...); err != nil {
			return err
		} else {
			_ = updateInfo.Merge(up)
		}
	}

	if len(arg.items) > 0 {
		if up, err := do.addItems(ctx, arg.items...); err != nil {
			return err
		} else {
			_ = updateInfo.Merge(up)
		}
	}

	if len(arg.packs) > 0 {
		if up, err := do.addPacks(ctx, arg.packs...); err != nil {
			return err
		} else {
			_ = updateInfo.Merge(up)
		}
	}

	do.AfterUpdate(ctx, updateInfo, arg.itemSource, arg.silent)

	return nil
}

func (do *StorageDomain) addItems(ctx core.Context, prizes ...*gamedata.ItemPrize) (updateInfo *object.UpdateInfo, err error) {
	if err := do.CanAddItemPrizes(prizes...); err != nil {
		return nil, err
	}

	storage := ctx.User().Storage()
	updateInfo = object.NewUpdateInfo(ctx.Now(), object.UpdateTypeAdd)

	for _, prize := range prizes {
		data := prize.Data()
		var before uint64
		if item := storage.Items[data.Id()]; item != nil {
			before = item.Amount()
		}
		if err := storage.AddItem(data, prize.Amount()); err != nil {
			return nil, err
		}
		if after := storage.Items[data.Id()].Amount(); after > before {
			updateInfo.AddItem(data, after-before)
		}
	}

	return updateInfo, nil
}

func (do *StorageDomain) CanAddItemPrizes(items ...*gamedata.ItemPrize) (err error) {
	if len(items) == 0 {
		return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData")
	}

	for _, item := range items {
		if item == nil || item.Data() == nil {
			return errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
		}

		if item.Amount() == 0 {
			return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData id=%d, amount=%d", item.Data().Id(), item.Amount())
		}
	}

	return nil
}

func (do *StorageDomain) addPacks(ctx core.Context, packs ...*gamedata.PackPrize) (updateInfo *object.UpdateInfo, err error) {
	if err := do.CanAddPackPrizes(packs...); err != nil {
		return nil, err
	}

	storage := ctx.User().Storage()
	updateInfo = object.NewUpdateInfo(ctx.Now(), object.UpdateTypeAdd)

	for _, prize := range packs {
		data := prize.Data()
		var before uint64
		if pack := storage.Packs[data.Id()]; pack != nil {
			before = pack.Amount()
		}
		if err := storage.AddPack(data, prize.Amount()); err != nil {
			return nil, err
		}
		if after := storage.Packs[data.Id()].Amount(); after > before {
			updateInfo.AddPack(data, after-before)
		}
	}

	return updateInfo, nil
}

func (do *StorageDomain) CanAddPackPrizes(packs ...*gamedata.PackPrize) error {
	if len(packs) == 0 {
		return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData")
	}

	for _, pack := range packs {
		if pack == nil || pack.Data() == nil {
			return errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourcePackData")
		}

		if pack.Amount() == 0 {
			return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData id=%d, amount=%d", pack.Data().Id(), pack.Amount())
		}
	}

	return nil
}

func (do *StorageDomain) addPrizes(ctx core.Context, prizes ...*gamedata.Prizes) (updateInfo *object.UpdateInfo, err error) {
	if err := do.CanAddPrizes(prizes...); err != nil {
		return nil, err
	}

	updateInfo = object.NewUpdateInfo(ctx.Now(), object.UpdateTypeAdd)

	for _, prize := range prizes {
		if items := prize.ItemPrizes(); len(items) > 0 {
			up, err := do.addItems(ctx, items...)
			if err != nil {
				return nil, err
			}
			_ = updateInfo.Merge(up)
		}

		if packs := prize.PackPrizes(); len(packs) > 0 {
			up, err := do.addPacks(ctx, packs...)
			if err != nil {
				return nil, err
			}
			_ = updateInfo.Merge(up)
		}
	}

	return updateInfo, nil
}

func (do *StorageDomain) CanAddPrizes(prizesList ...*gamedata.Prizes) error {
	if len(prizesList) == 0 {
		return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=Prizes")
	}
	for _, prizes := range prizesList {
		if err := prizes.Validate(); err != nil {
			return err
		}
	}

	return nil
}
