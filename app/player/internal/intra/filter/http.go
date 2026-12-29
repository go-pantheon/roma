package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type HttpFilter struct{}

func NewHttpFilter() *HttpFilter {
	return &HttpFilter{}
}

func (*HttpFilter) Server() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		next := withAdminRequests(handler, func(context.Context, any) (any, error) {
			return nil, status.Error(codes.PermissionDenied, "player HTTP allows admin requests only")
		})
		return func(ctx context.Context, req any) (any, error) {
			if !profile.IsDev() {
				return nil, zerrors.ErrProfileIllegal
			}
			return next(ctx, req)
		}
	}
}
