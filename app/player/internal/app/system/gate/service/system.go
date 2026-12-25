package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/system/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type SystemService struct {
	*climsg.UnimplementedSystemServiceServer

	uc  *biz.SystemUseCase
	log *slog.Logger
}

func NewSystemService(logger *slog.Logger, uc *biz.SystemUseCase) climsg.SystemServiceServer {
	return &SystemService{
		log: logger.With("module", "player/system/gate/service"),
		uc:  uc,
	}
}

func (s *SystemService) Heartbeat(ctx context.Context, cs *climsg.CSHeartbeat) (*climsg.SCHeartbeat, error) {
	return s.uc.Heartbeat(ctx.(core.Context), cs)
}
