package domain

import (
	"context"

	"github.com/go-pantheon/roma/pkg/space"
)

type Directory interface {
	space.Store
	List(context.Context, int64, int64) ([]space.State, error)
}
