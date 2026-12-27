package domain

import (
	"log/slog"
	"maps"

	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	adv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/pkg/errors"
)

func NewStorageDomain(logger *slog.Logger) *StorageDomain {
	return &StorageDomain{
		log: logger.With("module", "player/storage/gate/domain"),
	}
}

type StorageDomain struct {
	log *slog.Logger
}

func (do *StorageDomain) AfterUpdate(ctx core.Context, updateInfo *object.UpdateInfo, src adv1.ItemSource, silent bool) {
	if updateInfo == nil {
		return
	}

	var (
		itemIds   = make([]int64, 0, 16)
		packIds   = make([]int64, 0, 16)
		amountMsg = &climsg.SCPushItemUpdated{
			Items: make(map[int64]uint64, 16),
			Packs: make(map[int64]uint64, 16),
		}
	)

	storage := ctx.User().Storage()

	updateInfo.WalkItem(func(d *gamedata.ResourceItemData, _ uint64) {
		id := d.Id()
		itemIds = append(itemIds, id)

		if item := storage.Items[id]; item != nil {
			amountMsg.Items[id] = item.Amount()
		} else {
			amountMsg.Items[id] = 0
		}
	})

	updateInfo.WalkPack(func(d *gamedata.ResourcePackData, _ uint64) {
		id := d.Id()
		packIds = append(packIds, id)

		if pack := storage.Packs[id]; pack != nil {
			amountMsg.Packs[id] = pack.Amount()
		} else {
			amountMsg.Packs[id] = 0
		}
	})

	_ = ctx.EmitEvent(core.EventStorageItemUpdated, life.With(core.ArgKeyStorageItemIDs, itemIds))
	_ = ctx.EmitEvent(core.EventStoragePackUpdated, life.With(core.ArgKeyStoragePackIDs, packIds))

	ctx.Changed(object.ModuleKey)

	if !silent {
		_ = ctx.Push(int32(climod.ModuleID_Storage), int32(cliseq.StorageSeq_PushItemUpdated), ctx.UID(), amountMsg)
	}
}

func drawPackPrizes(packData *gamedata.ResourcePackData, count uint64) (*gamedata.ItemPrizes, error) {
	totals := make(map[int64]uint64)

	for range count {
		draw := packData.Rand()
		if !gamedata.IsItemPrizesValid(draw) {
			return nil, errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData id=%d", packData.Id())
		}

		for _, item := range draw.Items() {
			if item == nil || item.Data() == nil {
				return nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
			}
			if item.Amount() == 0 {
				return nil, errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData id=%d, amount=0", item.Data().Id())
			}

			d := item.Data()
			id, maxAmt := d.Id(), d.Max()
			if item.Amount() > maxAmt-totals[id] {
				return nil, errors.Errorf("storage item %d prize exceeds max %d", id, maxAmt)
			}

			totals[id] += item.Amount()
		}
	}

	return gamedata.TryNewItemPrizes(totals)
}

func (do *StorageDomain) UsePack(ctx core.Context, packData *gamedata.ResourcePackData) (*gamedata.ItemPrizes, error) {
	if packData == nil {
		return nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourcePackData")
	}

	storage := ctx.User().Storage()

	pack := storage.Packs[packData.Id()]
	if pack == nil || pack.Amount() == 0 {
		return nil, zerrors.ErrStoragePackNotFound
	}

	count := pack.Amount()
	if count > packData.Max() {
		return nil, errors.Errorf("storage pack %d amount %d exceeds max %d", packData.Id(), count, packData.Max())
	}

	prizes, err := drawPackPrizes(packData, count)
	if err != nil {
		return nil, err
	}

	items := prizes.Items()
	staged := &object.Storage{
		Items:         make(map[int64]*object.ItemInfo, len(items)),
		RecoveryInfos: make(map[int64]*object.RecoveryInfo),
	}
	updateInfo := object.NewUpdateInfo(ctx.Now(), object.UpdateTypeAdd)

	for _, prize := range items {
		d, amount := prize.Data(), prize.Amount()
		id, maxAmt := d.Id(), d.Max()

		var current uint64
		if existing := storage.Items[id]; existing != nil {
			current = existing.Amount()
			staged.Items[id] = object.NewItemInfo(existing.Data(), current)
		}
		if current > maxAmt || amount > maxAmt-current {
			return nil, errors.Errorf("storage item %d exceeds max %d", id, maxAmt)
		}
		if err := staged.AddItem(d, amount); err != nil {
			return nil, err
		}

		updateInfo.AddItem(d, amount)
	}
	updateInfo.AddPack(packData, count)

	if err := storage.SubPack(packData, count); err != nil {
		return nil, err
	}

	maps.Copy(storage.Items, staged.Items)
	maps.Copy(storage.RecoveryInfos, staged.RecoveryInfos)
	do.AfterUpdate(ctx, updateInfo, 0, false)

	return prizes, nil
}

func (do *StorageDomain) Recover(ctx core.Context) error {
	storage := ctx.User().Storage()
	ctime := ctx.Now()

	prizeList := make([]*gamedata.ItemPrize, 0, len(storage.RecoveryInfos))

	for _, rec := range storage.RecoveryInfos {
		toAdd := rec.Recover(ctime)
		if toAdd > 0 {
			prize, err := gamedata.TryNewItemPrize(rec.Id, toAdd)
			if err != nil {
				return err
			}

			prizeList = append(prizeList, prize)
		}
	}

	if len(prizeList) == 0 {
		return nil
	}

	return do.Add(ctx, WithItems(prizeList...), WithSilent(true))
}
