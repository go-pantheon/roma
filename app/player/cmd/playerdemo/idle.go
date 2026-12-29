package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

// Delay only the storage response. Worker idle detection, drain and binding
// all run through the same manager as the Player service.
type slowReleaseRepo struct {
	*memoryUserRepo
	releasing chan struct{}
}

func (r *slowReleaseRepo) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if t.Epoch == 1 {
		close(r.releasing)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return r.memoryUserRepo.Release(ctx, id, t, version)
}

func runIdleReconnect(ctx context.Context, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, reconnectWindow+10*time.Second)
	defer cancel()
	if err := runOnlineDemo(ctx, out); err != nil {
		return err
	}
	if err := runDrainDemo(ctx, out); err != nil {
		return err
	}
	if err := runHandoff(ctx, offlineSession, out); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "离线发奖后短连接超时，正常登录接手第 2 代，奖励仅入账一次。"); err != nil {
		return err
	}
	if err := runHandoff(ctx, reconnectSessions, out); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "第 2 代读到道具 1 的余额为 1，存档仍为版本 2，已释放写权。\nREACTIVATED 17 2")
	return err
}

type handoff func(context.Context, *core.Manager, *slowReleaseRepo, io.Writer) error

func runHandoff(ctx context.Context, run handoff, out io.Writer) error {
	node := newLocalNode(rand.Text())
	repo := &slowReleaseRepo{newMemoryUserRepo(node, false), make(chan struct{})}
	mgr, _ := core.NewManager(slog.Default(), node, domain.NewUserDomain(repo), nil)
	err := run(ctx, mgr, repo, out)
	if err = finishPlayer(ctx, mgr, err); err != nil {
		return err
	}
	snap := repo.Snapshot()
	if !node.Valid() || snap.held || snap.acquires != 2 || snap.releases != 2 || snap.saves != 2 || snap.version != 2 || snap.lastToken != snap.releaseToken {
		return errors.New("玩家退场后的写权或存档版本异常")
	}
	return nil
}

func developerContext(ctx context.Context) context.Context {
	uid := strconv.FormatInt(demoUID, 10)
	return xcontext.AppendToServerContext(ctx, xcontext.CtxStatus, "2",
		xcontext.CtxUID, uid, xcontext.CtxOID, uid, xcontext.CtxSID, "1", xcontext.CtxColor, demoColor)
}

func offlineSession(ctx context.Context, mgr *core.Manager, repo *slowReleaseRepo, out io.Writer) error {
	dev := developerContext(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.ExecuteEvent(dev, demoUID, grantItem) }()
	select {
	case err := <-done:
		return errors.Join(errors.New("离线操作未等到释放窗口"), err)
	case <-repo.releasing:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := duringRelease(ctx, mgr, repo, nil, out)
	return errors.Join(err, <-done)
}

func connectDemo(mgr *core.Manager, ctx context.Context, referer string) (*life.Session, error) {
	return mgr.Connect(demoGateContext(ctx, referer), demoUID, core.NewResponser(discardSend))
}

func reconnectSessions(ctx context.Context, mgr *core.Manager, repo *slowReleaseRepo, out io.Writer) error {
	first, err := connectDemo(mgr, ctx, "first")
	if err != nil {
		return err
	}
	token := first.Token()
	first.Close()
	second, err := connectDemo(mgr, ctx, "reused")
	if err != nil {
		return err
	}
	defer second.Close()
	if second.Token() != token || token.Epoch != 1 || first.Valid() {
		return errors.New("宽限期内没有复用原激活")
	}
	if err := grantOnce(second); err != nil {
		return err
	}
	second.Close()
	if _, err := fmt.Fprintln(out, "宽限期内换连复用了第 1 代，获得 1 份道具。"); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-repo.releasing:
	}
	return duringRelease(ctx, mgr, repo, second, out)
}

func duringRelease(ctx context.Context, mgr *core.Manager, repo *slowReleaseRepo, old *life.Session, out io.Writer) error {
	token := repo.Snapshot().lastToken
	if token.Epoch != 1 || (old != nil && token != old.Token()) {
		return errors.New("释放前写权异常")
	}

	short, end := context.WithTimeout(ctx, 80*time.Millisecond)
	early, err := connectDemo(mgr, short, "short")
	end()
	if early != nil {
		early.Close()
		return errors.New("释放完成前意外绑定")
	}
	snap := repo.Snapshot()
	if !errors.Is(err, context.DeadlineExceeded) || snap.acquires != 1 || snap.releases != 0 || !snap.held || snap.lastToken != token || snap.version != 2 {
		return errors.Join(errors.New("短期限连接未按预期结束，旧写权应保持到释放完成"), err)
	}
	bind, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	current, err := connectDemo(mgr, bind, "during-release")
	if err != nil {
		return err
	}
	defer current.Close()
	if _, err := fmt.Fprintln(out, "退场时短期限连接已超时退出。下一条连接等待旧写权释放后绑定成功。"); err != nil {
		return err
	}
	return verifyReactivated(old, token, current, repo.Snapshot())
}

func grantOnce(s *life.Session) error {
	return s.Call(func(c life.Context, _ *ownership.Window) error { return grantItem(c) })
}

func grantItem(c life.Context) error {
	prize, err := gamedata.TryNewItemPrize(1, 1)
	if err != nil {
		return err
	}
	return storage.NewStorageDomain(slog.Default()).Add(c.(core.Context), storage.WithItems(prize))
}

func verifyReactivated(old *life.Session, token ownership.Token, current *life.Session, snap repoSnapshot) error {
	next := current.Token()
	if !current.Valid() || next.Epoch != 2 || next.BootID != token.BootID || next.ActivationID == "" || next.ActivationID == token.ActivationID ||
		snap.acquires != 2 || snap.releases != 1 || !snap.held || snap.releaseToken != token || snap.lastToken != next {
		return errors.New("重新激活时写权交接不符")
	}
	if old != nil && (old.Valid() || !errors.Is(old.Call(func(life.Context, *ownership.Window) error { return nil }), xerrors.ErrLifeStopped)) {
		return errors.New("旧会话仍可执行操作")
	}
	return current.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		if item := u.Storage().Items[1]; u.ID != demoUID || u.Version != 2 || item == nil || item.Amount() != 1 {
			return errors.New("重连后玩家、存档版本或奖励余额不符")
		}
		return nil
	})
}
