package domain

import (
	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
)

func (do *StorageDomain) Clear(ctx core.Context) error {
	storage := ctx.User().Storage()
	if len(storage.Items) == 0 && len(storage.Packs) == 0 && len(storage.RecoveryInfos) == 0 {
		return nil
	}

	updateInfo := object.NewUpdateInfo(ctx.Now(), object.UpdateTypeSub)
	for _, item := range storage.Items {
		if item != nil && item.Data() != nil {
			updateInfo.AddItem(item.Data(), item.Amount())
		}
	}
	for _, pack := range storage.Packs {
		if pack != nil && pack.Data() != nil {
			updateInfo.AddPack(pack.Data(), pack.Amount())
		}
	}

	storage.Items = make(map[int64]*object.ItemInfo)
	storage.Packs = make(map[int64]*object.PackInfo)
	storage.RecoveryInfos = make(map[int64]*object.RecoveryInfo)

	// AfterUpdate skips changes that only remove recovery records.
	ctx.Changed(object.ModuleKey)
	do.AfterUpdate(ctx, updateInfo, 0, false)

	return nil
}

func (do *StorageDomain) SubPack(ctx core.Context, packData *gamedata.ResourcePackData, amount uint64) error {
	storage := ctx.User().Storage()
	if err := storage.SubPack(packData, amount); err != nil {
		return err
	}

	updateInfo := object.NewUpdateInfo(ctx.Now(), object.UpdateTypeSub)
	updateInfo.AddPack(packData, amount)
	do.AfterUpdate(ctx, updateInfo, 0, false)

	return nil
}
