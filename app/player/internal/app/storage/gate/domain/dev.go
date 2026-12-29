package domain

import (
	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
)

func (do *StorageDomain) Clear(ctx core.Context) error {
	storage := ctx.User().Storage()
	storage.Items = make(map[int64]*object.ItemInfo)
	storage.Packs = make(map[int64]*object.PackInfo)
	storage.RecoveryInfos = make(map[int64]*object.RecoveryInfo)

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
