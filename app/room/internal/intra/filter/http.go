package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	unimd "github.com/go-pantheon/roma/pkg/universe/middleware/dev"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

type HttpFilter struct{}

func NewHttpFilter() *HttpFilter {
	return &HttpFilter{}
}

func (*HttpFilter) Server() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		next := checkAdmin(handler)
		return func(ctx context.Context, req any) (any, error) {
			if !profile.IsDev() {
				return nil, zerrors.ErrProfileIllegal
			}
			ctx = xcontext.TransferToServerContext(unimd.TransformContext(ctx))
			return next(ctx, req)
		}
	}
}
