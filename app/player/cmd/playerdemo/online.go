package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type timedEvent struct {
	core.Context
	at time.Time
}

func (c timedEvent) Now() time.Time { return c.at }

func checkOnline(c core.Context) error {
	s := c.User().Status()
	if s.DailyOnlineDuration != 3*time.Second || s.TotalOnlineDuration != 204*time.Second {
		return fmt.Errorf("跨日在线时长异常，当天 %v，累计 %v", s.DailyOnlineDuration, s.TotalOnlineDuration)
	}
	return nil
}

func runOnlineDemo(ctx context.Context, out io.Writer) error {
	repo := newMemoryUserRepo(newLocalNode(rand.Text()), false)
	midnight := time.Date(2026, 12, 29, 0, 0, 0, 0, time.Local)

	users := domain.NewUserDomain(repo)
	mgr, _ := core.NewManager(slog.Default(), repo.node, users, nil)
	uc := biz.NewUserUseCase(mgr, users, storage.NewStorageDomain(slog.Default()), slog.Default())
	err := mgr.ExecuteEvent(developerContext(ctx), demoUID, func(c life.Context) error {
		clock := timedEvent{c.(core.Context), midnight.Add(3 * time.Second)}
		s := clock.User().Status()
		s.LatestOnlineAt = midnight.Add(-time.Second)
		s.LoginAt = s.LatestOnlineAt.Add(-100 * time.Second)
		s.NextDailyResetAt = midnight
		s.DailyOnlineDuration = 100 * time.Second
		s.TotalOnlineDuration = 200 * time.Second
		if err := uc.SecondTick(clock); err != nil {
			return err
		}
		if err := checkOnline(clock); err != nil {
			return err
		}
		reply, err := uc.Login(clock, &msg.CSLogin{})
		if err != nil {
			return err
		}
		if reply.GetCode() != msg.SCLogin_Succeeded {
			return errors.New("跨日后登录被拒绝")
		}
		return checkOnline(clock)
	})
	if err = finishPlayer(ctx, mgr, err); err != nil {
		return err
	}
	first := repo.Snapshot()
	if err := checkRelease(repo.node, repoSnapshot{}, first); err != nil {
		return err
	}
	reload, _ := core.NewManager(slog.Default(), repo.node, domain.NewUserDomain(repo), nil)
	err = reload.ExecuteEvent(ctx, demoUID, func(c life.Context) error {
		player := c.(core.Context)
		if err := checkOnline(player); err != nil {
			return err
		}
		s := player.User().Status()
		_, err := fmt.Fprintf(out, "跨日 23:59:59 → 00:00:03，立即登录并重载后，当天 %d 秒，累计 %d 秒。\n", s.DailyOnlineDuration/time.Second, s.TotalOnlineDuration/time.Second)
		return err
	})
	if err = finishPlayer(ctx, reload, err); err != nil {
		return err
	}
	return checkRelease(repo.node, first, repo.Snapshot())
}
