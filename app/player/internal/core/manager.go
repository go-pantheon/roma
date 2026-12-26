package core

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/data"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type Manager struct {
	*life.Manager
}

func NewManager(logger *slog.Logger, node ownership.Node, userDo *domain.UserDomain, pusher *data.PushRepo) (*Manager, func()) {
	newPersister := func(ctx context.Context, uid int64, allowBorn bool) (persister life.Persistent, born bool, err error) {
		return newUserPersister(ctx, userDo, uid, allowBorn)
	}

	lifeMgr, stopFunc := life.NewManager(logger, node, pusher, newContext, newPersister)

	m := &Manager{
		Manager: lifeMgr,
	}

	return m, func() {
		if err := stopFunc(); err != nil {
			logger.Error("stop manager failed", "error", err)
		}
	}
}

type eventFunc func(wctx Context, arg *life.EventArg) (err error)

func (m *Manager) RegisterEvent(et life.WorkerEventType, f eventFunc) {
	m.RegisterCustomEvent(et, func(wctx life.Context, arg *life.EventArg) (err error) {
		return f(wctx.(Context), arg)
	})
}

func (m *Manager) RegisterSecondTick(f func(ctx Context) error) {
	m.Manager.RegisterSecondTick(func(ctx life.Context) error {
		return f(ctx.(Context))
	})
}

func (m *Manager) RegisterMinuteTick(f func(ctx Context) error) {
	m.Manager.RegisterMinuteTick(func(ctx life.Context) error {
		return f(ctx.(Context))
	})
}

func (m *Manager) RegisterOnLoadEvent(f func(ctx Context) error) {
	m.Manager.RegisterOnLoadEvent(func(ctx life.Context) error {
		return f(ctx.(Context))
	})
}

func (m *Manager) RegisterOnCreatedEvent(f func(ctx Context) error) {
	m.Manager.RegisterOnCreatedEvent(func(ctx life.Context) error {
		return f(ctx.(Context))
	})
}

func (m *Manager) ExecuteEvent(ctx context.Context, uid int64, f life.EventFunc) (err error) {
	return m.Execute(ctx, uid, NewResponser(mockSendFunc), f)
}
