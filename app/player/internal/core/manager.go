package core

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type Manager struct {
	*life.Manager
	sid startup.ServerID
}

// ServerID returns the fixed logical server ID enforced by this manager.
func (m *Manager) ServerID() startup.ServerID {
	if m == nil || !m.sid.Valid() {
		return startup.ServerID(startup.DefaultServerID)
	}
	return m.sid
}

func NewManager(logger *slog.Logger, node ownership.Node, userDo *domain.UserDomain) (*Manager, func()) {
	return NewManagerWithSID(logger, node, userDo, startup.ServerID(startup.DefaultServerID))
}

func NewManagerWithSID(logger *slog.Logger, node ownership.Node, userDo *domain.UserDomain, sid startup.ServerID) (*Manager, func()) {
	if !sid.Valid() {
		panic("player core: invalid server id")
	}
	localSID := sid.Int64()
	newPersister := func(ctx context.Context, uid int64, allowBorn bool) (persister life.Persistent, born bool, err error) {
		return newUserPersisterWithSID(ctx, userDo, uid, allowBorn, localSID)
	}

	lifeMgr, stopFunc := life.NewManager(logger, node, newContext, newPersister)
	lifeMgr.SetConnectGuard(
		func(ctx context.Context) error {
			incomingSID, err := ownership.ParseContextSID(ctx)
			if err != nil || incomingSID != localSID {
				return ownership.ErrWrongServer
			}
			return nil
		},
		func(ctx context.Context, p life.Persistent) error {
			incomingSID, err := ownership.ParseContextSID(ctx)
			if err != nil || incomingSID != localSID {
				return ownership.ErrWrongServer
			}
			up, ok := p.(*UserPersister)
			if !ok || !up.allowsSID(incomingSID) {
				return ownership.ErrWrongServer
			}
			return nil
		},
	)

	m := &Manager{
		Manager: lifeMgr,
		sid:     sid,
	}

	return m, func() {
		if err := stopFunc(); err != nil {
			logger.Error("stop manager failed", "kind", sli.ClassifyError(err))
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
