package biz

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/user/admin/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/userregister"
	"github.com/go-pantheon/roma/app/player/internal/core"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

type UserUseCase struct {
	log *slog.Logger
	mgr *core.Manager
	do  *domain.UserDomain
}

func NewUserUseCase(mgr *core.Manager, do *domain.UserDomain, logger *slog.Logger) *UserUseCase {
	uc := &UserUseCase{
		log: logger.With("module", "player/user/admin/biz"),
		mgr: mgr,
		do:  do,
	}

	return uc
}

func (uc *UserUseCase) GetByID(ctx context.Context, uid int64) (p *dbv1.UserProto, err error) {
	p = dbv1.UserProtoPool.Get()
	p.Id = uid

	err = uc.do.GetByID(ctx, p, userregister.AllModuleKeys())
	if err != nil {
		return nil, err
	}

	return p, nil
}

func (uc *UserUseCase) GetList(ctx context.Context, start, limit int64, conds map[life.ModuleKey]*dbv1.UserModuleProto) ([]*dbv1.UserProto, int64, error) {
	return uc.do.GetList(ctx, start, limit, conds, userregister.AllModuleKeys())
}
