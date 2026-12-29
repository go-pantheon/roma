package service

import (
	"context"
	"log/slog"
	"net/http"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/multicast"
	"google.golang.org/grpc"
)

type BroadcasterService struct {
	v1.UnimplementedPushServiceServer

	uc     *biz.BroadcasterUsecase
	logger *slog.Logger
}

func NewBroadcasterService(uc *biz.BroadcasterUsecase, logger *slog.Logger) *BroadcasterService {
	return &BroadcasterService{
		uc:     uc,
		logger: logger,
	}
}

func (s *BroadcasterService) Push(ctx context.Context, req *v1.PushRequest) (*v1.PushResponse, error) {
	err := s.uc.Push(ctx, req.Uid, req.Color, req.Bodies)
	if err != nil {
		return nil, err
	}
	return &v1.PushResponse{}, nil
}

func (s *BroadcasterService) Multicast(ctx context.Context, req *v1.MulticastRequest) (*v1.MulticastResponse, error) {
	report, err := s.MulticastWithReport(ctx, req)
	if report != (multicast.Report{}) && grpc.ServerTransportStreamFromContext(ctx) != nil {
		if trailerErr := grpc.SetTrailer(ctx, report.Trailer()); trailerErr != nil && err == nil {
			return nil, trailerErr
		}
	}
	if err != nil {
		return nil, err
	}
	return &v1.MulticastResponse{}, nil
}

func (s *BroadcasterService) MulticastWithReport(ctx context.Context, req *v1.MulticastRequest) (multicast.Report, error) {
	return s.uc.MulticastWithReport(ctx, req.GetUids(), req.GetColor(), req.GetBodies())
}

func (s *BroadcasterService) DirectBroadcastEnabled() bool {
	return s.uc.DirectBroadcastEnabled()
}

func (s *BroadcasterService) Broadcast(ctx context.Context, req *v1.BroadcastRequest) (*v1.BroadcastResponse, error) {
	if s.uc.DirectBroadcastEnabled() {
		if grpc.ServerTransportStreamFromContext(ctx) == nil {
			return nil, kerrors.New(http.StatusNotImplemented, "BROADCAST_HTTP_DISABLED", "http broadcast is disabled when direct gate broadcast is enabled")
		}
		report, err := s.uc.BroadcastWithReport(ctx, req.GetColor(), req.GetSid(), req.GetBodies())
		if len(report.Results) > 0 {
			if trailerErr := grpc.SetTrailer(ctx, report.Trailer()); trailerErr != nil && err == nil {
				return nil, trailerErr
			}
		}
		if err != nil {
			return nil, err
		}
		return &v1.BroadcastResponse{}, nil
	}
	err := s.uc.Broadcast(ctx, req.GetColor(), req.GetSid(), req.GetBodies())
	if err != nil {
		return nil, err
	}
	return &v1.BroadcastResponse{}, nil
}
