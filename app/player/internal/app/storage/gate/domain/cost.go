package domain

import (
	"math"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/pkg/errors"
)

func (do *StorageDomain) Cost(ctx core.Context, toCosts *gamedata.Costs) error {
	if err := do.Recover(ctx); err != nil {
		do.log.Error("recover failed before cost", "kind", sli.ClassifyError(err))
		return err
	}

	notify, err := do.Spend(ctx, toCosts)
	if err != nil {
		return err
	}

	if notify != nil {
		notify()
	}

	return nil
}

// Spend uses current balances without triggering recovery. The caller runs
// the returned notification after applying related changes in this callback.
func (do *StorageDomain) Spend(ctx core.Context, toCosts *gamedata.Costs) (func(), error) {
	if err := do.CanCost(ctx, toCosts); err != nil {
		return nil, err
	}

	if toCosts == nil || toCosts.IsEmpty() {
		return nil, nil
	}

	storage := ctx.User().Storage()
	now := ctx.Now()
	updateInfo := object.NewUpdateInfo(now, object.UpdateTypeSub)

	changed := false
	for _, cost := range toCosts.ItemList() {
		if cost.Amount() == 0 {
			continue
		}
		id := cost.Data().Id()
		item := storage.Items[id]
		if rec := storage.RecoveryInfos[id]; rec != nil {
			rec.StartAfterSpend(now, item.Amount())
		}
		item.Sub(cost.Amount())
		updateInfo.AddItem(cost.Data(), cost.Amount())
		changed = true
	}
	if !changed {
		return nil, nil
	}

	ctx.Changed(object.ModuleKey)

	notice := do.captureNotice(ctx, updateInfo)

	return func() {
		notice.notify(ctx, false)
	}, nil
}

func (do *StorageDomain) CanCost(ctx core.Context, toCosts *gamedata.Costs) error {
	if toCosts == nil || toCosts.IsEmpty() {
		return nil
	}

	storage := ctx.User().Storage()
	required := make(map[int64]uint64, len(toCosts.ItemList()))

	var err error

	toCosts.Walk(func(itemCost *gamedata.ItemCost) bool {
		if itemCost == nil || itemCost.Data() == nil {
			err = errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
			return false
		}

		id := itemCost.Data().Id()
		amount := itemCost.Amount()
		if amount == 0 {
			return true
		}

		item := storage.Items[id]
		if item == nil {
			err = errors.Wrapf(zerrors.ErrCostInsufficient, "Data=ResourceItemData id=%d", id)
			return false
		}

		prev := required[id]
		if amount > math.MaxUint64-prev || item.Amount() < prev+amount {
			err = errors.Wrapf(zerrors.ErrCostInsufficient, "Data=ResourceItemData id=%d", id)
			return false
		}

		required[id] = prev + amount
		return true
	})

	return err
}
