package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"time"

	plunder "github.com/go-pantheon/roma/app/player/internal/app/plunder/gate/domain"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/biz"
	items "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	users "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type loginSample struct {
	second     int64
	balance    uint64
	checkpoint int64
}

func loginRecovery(ctx context.Context, out io.Writer) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	var start int64
	for visit, steps := range [][]loginSample{
		{{0, 10, 0}},
		{{21, 12, 20}, {21, 12, 20}, {22, 12, 20}},
		{{30, 13, 30}},
		{{30, 13, 30}},
	} {
		log := slog.Default()
		userDo := users.NewUserDomain(repo)
		mgr, _ := core.NewManager(log, repo.node, userDo, nil)
		inventory := items.NewStorageDomain(log)
		storage.NewStorageUseCase(mgr, log, inventory, plunder.NewPlunderDomain(log))
		login := biz.NewUserUseCase(mgr, userDo, inventory, log)
		request := ctx
		if visit == 0 {
			request = developerContext(ctx)
		}
		before := repo.Snapshot()
		err := mgr.ExecuteEvent(request, demoUID, func(c life.Context) error {
			player := c.(core.Context)
			if visit == 0 {
				start = player.User().Storage().EncodeClient().RecoveryInfos[3].GetUpdatedAt()
				if start <= 0 {
					return fmt.Errorf("初始恢复时间缺失")
				}
			}
			for _, step := range steps {
				if err := step.verify(player, login, start, visit == 0, out); err != nil {
					return err
				}
			}
			return nil
		})
		if err = finishPlayer(ctx, mgr, err); err != nil {
			return err
		}
		after := repo.Snapshot()
		if visit < 3 {
			err = checkJourneyDrain(mgr, repo.node.Valid(), before, after)
		} else {
			err = checkRelease(repo.node, before, after)
		}
		if err != nil {
			return err
		}
		saved, err := savedUser(repo)
		if err != nil {
			return err
		}
		state := saved.Modules["storage"].GetStorage()
		last := steps[len(steps)-1]
		if saved.Id != demoUID || saved.Version != after.version ||
			state.GetItems()[3] != last.balance || state.GetRecoveryInfos()[3].GetUpdatedAt() != start+last.checkpoint {
			return fmt.Errorf("第 %d 秒存档余额或恢复时间异常", last.second)
		}
	}
	_, err := fmt.Fprintln(out, "离线恢复已保存，重载后仍为 13 个。")
	return err
}

func (sample loginSample) verify(player core.Context, login *biz.UserUseCase, start int64, newborn bool, out io.Writer) error {
	at := timedEvent{player, time.Unix(start+sample.second, 0)}
	reply, err := login.Login(at, &msg.CSLogin{})
	if err != nil {
		return err
	}
	result := reply.GetUser().GetStorage()
	got := result.GetItems()[3]
	if reply.GetCode() != msg.SCLogin_Succeeded || reply.GetNewborn() != newborn ||
		reply.GetServerTime() != at.Now().Unix() ||
		got != sample.balance || result.GetRecoveryInfos()[3].GetUpdatedAt() != start+sample.checkpoint {
		return fmt.Errorf("第 %d 秒登录回包异常，余额 %d，预期 %d", sample.second, got, sample.balance)
	}
	if _, err = fmt.Fprintf(out, "第 %d 秒登录，首包道具 3 余额 %d。\n", sample.second, got); err != nil {
		return err
	}
	return nil
}
