package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"

	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

func runPrizes(ctx context.Context, out io.Writer) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	var prev repoSnapshot
	for range 2 {
		err := visitPlayer(ctx, repo, discardSend, func(_ *core.Manager, s *life.Session) error {
			return s.Call(func(c life.Context, _ *ownership.Window) error {
				if prev.exists {
					return prizeBalance(c.(core.Context), 6, 4)
				}
				return applyPrizes(c.(core.Context), out)
			})
		})
		if err != nil {
			return err
		}
		snap := repo.Snapshot()
		if err := checkRelease(repo.node, prev, snap); err != nil {
			return err
		}
		prev = snap
	}
	_, err := fmt.Fprintln(out, "空奖励与含非法项的整批奖励均被拒绝。重载后仍为道具 6，礼包 4。")
	return err
}

func applyPrizes(ctx core.Context, out io.Writer) error {
	items, err := gamedata.TryNewItemPrizes(map[int64]uint64{1: 3})
	if err != nil {
		return err
	}
	packs, err := gamedata.TryNewPackPrizes(map[int64]uint64{1: 2})
	if err != nil {
		return err
	}
	itemOnly, err := gamedata.TryNewPrizes(items, nil)
	if err != nil {
		return err
	}
	packOnly, err := gamedata.TryNewPrizes(nil, packs)
	if err != nil {
		return err
	}
	inventory := storage.NewStorageDomain(slog.Default())
	for _, step := range []struct {
		name         string
		prize        *gamedata.Prizes
		items, packs uint64
	}{
		{"纯道具", itemOnly, 3, 0},
		{"纯礼包", packOnly, 3, 2},
		{"合并奖励", itemOnly.Merge(packOnly), 6, 4},
	} {
		if err := inventory.Add(ctx, storage.WithPrizes(step.prize)); err != nil {
			return err
		}
		if err := prizeBalance(ctx, step.items, step.packs); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "%s · 道具 %d，礼包 %d\n", step.name, step.items, step.packs); err != nil {
			return err
		}
	}
	for _, batch := range [][]*gamedata.Prizes{nil, {itemOnly, nil}} {
		if err := inventory.Add(ctx, storage.WithPrizes(batch...)); !errors.Is(err, zerrors.ErrEmptyPrize) {
			return errors.Join(errors.New("非法奖励拒绝结果异常"), err)
		}
		if err := prizeBalance(ctx, 6, 4); err != nil {
			return err
		}
	}
	// A separate option must not bypass validation of the complete batch.
	copyItem := *gamedata.GetResourceItemData(1)
	foreign := gamedata.NewItemPrize(&copyItem, 5)
	if err := inventory.Add(ctx, storage.WithPrizes(packOnly), storage.WithItems(foreign)); !errors.Is(err, zerrors.ErrGameDataNotFound) {
		return errors.Join(errors.New("未拒绝非目录道具"), err)
	}
	return prizeBalance(ctx, 6, 4)
}

func prizeBalance(ctx core.Context, items, packs uint64) error {
	b := ctx.User().Storage().EncodeClient()
	if b.Items[1] != items || b.Packs[1] != packs {
		return fmt.Errorf("奖励余额不符，道具 %d，礼包 %d", b.Items[1], b.Packs[1])
	}
	return nil
}
