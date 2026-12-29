package domain

import (
	"log/slog"
	"maps"
	"slices"
	"time"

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

	onItemsAdded func(core.Context, []int64) func()
	onPackOpened func([]int64)
}

// OnPackOpened registers an observer at startup. It receives zero-based
// group indices after a successful inventory change, before persistence.
func (do *StorageDomain) OnPackOpened(observe func([]int64)) {
	do.onPackOpened = observe
}

// OnItemsAdded is set once during service assembly, before any player starts.
// The hook mutates this player synchronously and returns only pending notifications.
func (do *StorageDomain) OnItemsAdded(fn func(core.Context, []int64) func()) {
	do.onItemsAdded = fn
}

type updateNotice struct {
	itemIds      []int64
	itemBalances []uint64
	packIds      []int64
	amountMsg    *climsg.SCPushItemUpdated
}

func (do *StorageDomain) captureNotice(ctx core.Context, updateInfo *object.UpdateInfo) *updateNotice {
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

	slices.Sort(itemIds)
	itemBalances := make([]uint64, len(itemIds))
	for i, id := range itemIds {
		itemBalances[i] = amountMsg.Items[id]
	}

	updateInfo.WalkPack(func(d *gamedata.ResourcePackData, _ uint64) {
		id := d.Id()
		packIds = append(packIds, id)

		if pack := storage.Packs[id]; pack != nil {
			amountMsg.Packs[id] = pack.Amount()
		} else {
			amountMsg.Packs[id] = 0
		}
	})

	slices.Sort(packIds)

	return &updateNotice{
		itemIds:      itemIds,
		itemBalances: itemBalances,
		packIds:      packIds,
		amountMsg:    amountMsg,
	}
}

func (n *updateNotice) notify(ctx core.Context, silent bool) {
	if len(n.itemIds) > 0 {
		_ = ctx.EmitEvent(
			core.EventStorageItemUpdated,
			life.With(core.ArgKeyStorageItemIDs, n.itemIds),
			life.With(core.ArgKeyStorageItemBalances, n.itemBalances),
		)
	}

	if len(n.packIds) > 0 {
		_ = ctx.EmitEvent(core.EventStoragePackUpdated, life.With(core.ArgKeyStoragePackIDs, n.packIds))
	}

	if !silent && (len(n.itemIds) > 0 || len(n.packIds) > 0) {
		_ = ctx.Push(int32(climod.ModuleID_Storage), int32(cliseq.StorageSeq_PushItemUpdated), ctx.UID(), n.amountMsg)
	}
}

func (do *StorageDomain) AfterUpdate(ctx core.Context, updateInfo *object.UpdateInfo, src adv1.ItemSource, silent bool) {
	if updateInfo == nil {
		return
	}

	notice := do.captureNotice(ctx, updateInfo)
	if len(notice.itemIds) == 0 && len(notice.packIds) == 0 {
		return
	}

	ctx.Changed(object.ModuleKey)

	var post func()
	if updateInfo.Type() == object.UpdateTypeAdd && len(notice.itemIds) > 0 && do.onItemsAdded != nil {
		post = do.onItemsAdded(ctx, slices.Clone(notice.itemIds))
	}
	notice.notify(ctx, silent)
	if post != nil {
		post()
	}
}

func drawPackPrizes(packData *gamedata.ResourcePackData, count uint64, observe bool) (*gamedata.ItemPrizes, []int64, error) {
	totals := make(map[int64]uint64)

	var groups []int64
	for range count {
		draw, group, err := packData.Draw()
		if err != nil {
			return nil, nil, err
		}
		if observe {
			groups = append(groups, group)
		}
		if !gamedata.IsItemPrizesValid(draw) {
			return nil, nil, errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData id=%d", packData.Id())
		}

		for _, item := range draw.Items() {
			if item == nil || item.Data() == nil {
				return nil, nil, errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
			}
			if item.Amount() == 0 {
				return nil, nil, errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData id=%d, amount=0", item.Data().Id())
			}

			d := item.Data()
			id, maxAmt := d.Id(), d.Max()
			if item.Amount() > maxAmt-totals[id] {
				return nil, nil, errors.Wrapf(zerrors.ErrStorageItemCapacity, "storage item %d prize exceeds max %d", id, maxAmt)
			}

			totals[id] += item.Amount()
		}
	}

	prizes, err := gamedata.TryNewItemPrizes(totals)
	return prizes, groups, err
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

	prizes, groups, err := drawPackPrizes(packData, count, do.onPackOpened != nil)
	if err != nil {
		return nil, err
	}

	items := prizes.Items()
	staged := &object.Storage{
		Items:         make(map[int64]*object.ItemInfo, len(items)),
		RecoveryInfos: make(map[int64]*object.RecoveryInfo),
	}
	now := ctx.Now()
	updateInfo := object.NewUpdateInfo(now, object.UpdateTypeAdd)

	for _, prize := range items {
		d, amount := prize.Data(), prize.Amount()
		id, maxAmt := d.Id(), d.Max()

		var current uint64
		if existing := storage.Items[id]; existing != nil {
			current = existing.Amount()
			staged.Items[id] = object.NewItemInfo(existing.Data(), current)
		}
		if current > maxAmt || amount > maxAmt-current {
			return nil, errors.Wrapf(zerrors.ErrStorageItemCapacity, "storage item %d exceeds max %d", id, maxAmt)
		}
		if err := staged.AddItemAt(d, amount, now); err != nil {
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
	if do.onPackOpened != nil {
		do.onPackOpened(groups)
	}

	return prizes, nil
}

func (do *StorageDomain) Recover(ctx core.Context) error {
	storage := ctx.User().Storage()
	ctime := ctx.Now()

	type checkpoint struct {
		rec *object.RecoveryInfo
		at  time.Time
	}
	pending := make([]checkpoint, 0, len(storage.RecoveryInfos))
	prizeList := make([]*gamedata.ItemPrize, 0, len(storage.RecoveryInfos))

	for _, rec := range storage.RecoveryInfos {
		if rec == nil {
			return errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=RecoveryInfo")
		}

		var balance uint64
		if item := storage.Items[rec.Id]; item != nil {
			balance = item.Amount()
		}
		toAdd, next, touch := rec.PreviewBalance(ctime, balance)
		if !touch {
			continue
		}

		if toAdd > 0 {
			prize, err := gamedata.TryNewItemPrize(rec.Id, toAdd)
			if err != nil {
				return err
			}

			prizeList = append(prizeList, prize)
		}

		pending = append(pending, checkpoint{rec, next})
	}

	if len(pending) == 0 {
		return nil
	}

	var update *object.UpdateInfo
	if len(prizeList) > 0 {
		var err error
		update, err = do.addItems(ctx, prizeList...)
		if err != nil {
			return err
		}
	}
	for _, change := range pending {
		change.rec.CommitRecover(change.at)
	}
	ctx.Changed(object.ModuleKey)
	do.AfterUpdate(ctx, update, 0, true)
	return nil
}
