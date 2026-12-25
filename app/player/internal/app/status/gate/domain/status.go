package domain

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/roma/app/player/internal/app/status/gate/domain/object"
)

type StatusDomain struct {
	log *slog.Logger
}

func NewStatusDomain(logger *slog.Logger) *StatusDomain {
	return &StatusDomain{
		log: logger.With("module", "player/status/gate/domain"),
	}
}

func (d *StatusDomain) GetStatus(ctx context.Context, uid int64) (*object.Status, error) {
	return nil, nil
}
