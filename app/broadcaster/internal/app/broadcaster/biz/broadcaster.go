package biz

import (
	"context"
	"errors"
	"log/slog"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func (uc *BroadcasterUsecase) DirectBroadcastEnabled() bool {
	return uc.pubDo.DirectBroadcastEnabled()
}

func (uc *BroadcasterUsecase) Broadcast(ctx context.Context, color string, sid int64, bodies []*v1.PushBody) error {
	if uc.pubDo.DirectBroadcastEnabled() {
		_, err := uc.BroadcastWithReport(ctx, color, sid, bodies)
		return err
	}
	if err := uc.pubDo.Broadcast(ctx, color, sid, bodies); err != nil {
		return xerrors.APIDBFailed(err.Error()).WithCause(err)
	}
	return nil
}

func (uc *BroadcasterUsecase) BroadcastWithReport(ctx context.Context, color string, sid int64, bodies []*v1.PushBody) (downlink.Report, error) {
	report, err := uc.pubDo.BroadcastWithReport(ctx, color, sid, bodies)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidAnnouncement) {
			return report, status.Error(codes.InvalidArgument, err.Error())
		}
		if errors.Is(err, data.ErrDiscoveryDomainMismatch) {
			return downlink.Report{}, status.Error(codes.PermissionDenied, err.Error())
		}
		if errors.Is(err, data.ErrDiscoverySnapshot) {
			return downlink.Report{}, status.Error(codes.Unavailable, "gate discovery unavailable")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return downlink.Report{}, status.FromContextError(err).Err()
		}
		return report, xerrors.APIDBFailed(err.Error()).WithCause(err)
	}
	return report, nil
}
