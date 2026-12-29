package biz

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/multicast"
)

type BroadcasterUsecase struct {
	pubDo  *domain.PubDomain
	logger *slog.Logger
}

func NewBroadcasterUsecase(pubDomain *domain.PubDomain, logger *slog.Logger) *BroadcasterUsecase {
	return &BroadcasterUsecase{
		pubDo:  pubDomain,
		logger: logger,
	}
}

func (uc *BroadcasterUsecase) Push(ctx context.Context, uid int64, color string, bodies []*v1.PushBody) error {
	err := uc.pubDo.Push(ctx, uid, color, bodies)
	if err != nil {
		return xerrors.APIDBFailed(err.Error()).WithCause(err)
	}
	return nil
}

func (uc *BroadcasterUsecase) Multicast(ctx context.Context, uids []int64, color string, bodies []*v1.PushBody) error {
	_, err := uc.MulticastWithReport(ctx, uids, color, bodies)
	return err
}

func (uc *BroadcasterUsecase) MulticastWithReport(ctx context.Context, uids []int64, color string, bodies []*v1.PushBody) (multicast.Report, error) {
	report, err := uc.pubDo.MulticastWithReport(ctx, uids, color, bodies)
	if err != nil {
		return report, xerrors.APIDBFailed(err.Error()).WithCause(err)
	}
	return report, nil
}

func (uc *BroadcasterUsecase) Broadcast(ctx context.Context, color string, sid int64, bodies []*v1.PushBody) error {
	if err := uc.pubDo.Broadcast(ctx, color, sid, bodies); err != nil {
		return xerrors.APIDBFailed(err.Error()).WithCause(err)
	}
	return nil
}
