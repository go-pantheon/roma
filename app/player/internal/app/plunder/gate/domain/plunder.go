package domain

import (
	"log/slog"
)

type PlunderDomain struct {
	log *slog.Logger
}

func NewPlunderDomain(logger *slog.Logger) *PlunderDomain {
	do := &PlunderDomain{
		log: logger.With("module", "player/gate/domain/plunder"),
	}

	return do
}
