package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"time"

	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

func runRecovery(ctx context.Context, out io.Writer) error {
	for _, split := range []int{20, 11, 19} {
		if err := recoveryTimeline(ctx, split); err != nil {
			return fmt.Errorf("第 %d 秒保存后的恢复异常: %w", split, err)
		}
	}
	_, err := fmt.Fprintln(out, "道具 3 从 10 个开始，20 秒、11+9 秒、19+1 秒重载后均为 12 个。满额扣料后第 9 秒为 99，第 10 秒为 100。")
	return err
}

func recoveryTimeline(ctx context.Context, split int) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	var start time.Time
	for visit := range 3 {
		log := slog.Default()
		mgr, _ := core.NewManager(log, repo.node, domain.NewUserDomain(repo), nil)
		items := storage.NewStorageDomain(log)
		before := repo.Snapshot()
		eventCtx := ctx
		if visit == 0 {
			eventCtx = developerContext(ctx)
		}
		err := mgr.ExecuteEvent(eventCtx, demoUID, func(c life.Context) error {
			player := c.(core.Context)
			if visit == 0 {
				initial, err := gamedata.TryNewItemPrize(3, 10)
				if err != nil {
					return err
				}
				if err = items.Add(player, storage.WithItems(initial), storage.WithSilent(true)); err != nil {
					return err
				}
				info := player.User().Storage().EncodeClient().RecoveryInfos[3]
				if info == nil || info.UpdatedAt <= 0 {
					return fmt.Errorf("缺少道具 3 恢复记录")
				}
				start = time.Unix(info.UpdatedAt, 0)
			}
			return checkRecoveryVisit(player, items, start, visit, split)
		})
		if err = finishPlayer(ctx, mgr, err); err != nil {
			return err
		}
		after := repo.Snapshot()
		if after.held || after.releases != visit+1 || after.lastToken != after.releaseToken || !repo.node.Valid() ||
			after.lastToken.ActivationID == before.lastToken.ActivationID {
			return fmt.Errorf("第 %d 次恢复未正常释放", visit+1)
		}
	}
	return nil
}

func checkRecoveryVisit(player core.Context, items *storage.StorageDomain, start time.Time, visit, split int) error {
	at := func(seconds int) timedEvent {
		return timedEvent{player, start.Add(time.Duration(seconds) * time.Second)}
	}
	switch visit {
	case 0:
		return items.Recover(at(split))
	case 1:
		if err := items.Recover(at(20)); err != nil {
			return err
		}
		if err := items.Recover(at(8)); err != nil {
			return err
		}
	}
	if got := player.User().Storage().EncodeClient().Items[3]; got != 12 {
		return fmt.Errorf("道具 3 余额为 %d，预期 12", got)
	}
	if visit == 2 && split == 19 {
		return recoverAfterSpend(items, at)
	}
	return nil
}

func recoverAfterSpend(items *storage.StorageDomain, at func(int) timedEvent) error {
	cost, err := gamedata.TryNewCosts(map[int64]uint64{3: 1})
	if err != nil {
		return err
	}
	if err = items.Recover(at(1000)); err != nil {
		return err
	}
	if err = items.Cost(at(1019), cost); err != nil {
		return err
	}
	for _, step := range []struct {
		second int
		want   uint64
	}{{1028, 99}, {1029, 100}} {
		c := at(step.second)
		if err = items.Recover(c); err != nil {
			return err
		}
		if got := c.User().Storage().EncodeClient().Items[3]; got != step.want {
			return fmt.Errorf("满额扣料后 %d 秒余额为 %d，预期 %d", step.second-1019, got, step.want)
		}
	}
	return nil
}
