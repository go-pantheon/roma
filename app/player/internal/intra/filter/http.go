package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

type HttpFilter struct {
	mgr *core.Manager
}

func NewHttpFilter(mgr *core.Manager) *HttpFilter {
	md := &HttpFilter{
		mgr: mgr,
	}

	return md
}

func (md *HttpFilter) Server() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		next := withAdminRequests(handler, func(ctx context.Context, req any) (any, error) {
			return executeEvent(ctx, md.mgr, handler, req)
		})
		return func(ctx context.Context, req any) (any, error) {
			if !profile.IsDev() {
				return nil, zerrors.ErrProfileIllegal
			}
			return next(ctx, req)
		}
	}
}
