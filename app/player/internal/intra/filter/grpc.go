package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/core"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/user/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GrpcFilter struct {
	mgr *core.Manager
}

func NewGrpcFilter(mgr *core.Manager) *GrpcFilter {
	md := &GrpcFilter{mgr: mgr}
	return md
}

func (md *GrpcFilter) Server() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return withUserReads(handler, func(ctx context.Context, req any) (any, error) {
			if !life.IsInnerContext(ctx) {
				return handler(ctx, req)
			}
			return executeEvent(ctx, md.mgr, handler, req)
		})
	}
}

// UserAdmin reads committed snapshots and needs no player activation or routing OID.
func withUserReads(handler, next middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		switch req.(type) {
		case *adminv1.GetByIdRequest, *adminv1.UserListRequest:
			if !life.IsInnerContext(ctx) {
				return nil, status.Error(codes.PermissionDenied, "user admin read requires an internal caller")
			}
			return handler(ctx, req)
		default:
			return next(ctx, req)
		}
	}
}

func executeEvent(ctx context.Context, mgr *core.Manager, handler middleware.Handler, req any) (any, error) {
	oid, err := xcontext.OID(ctx)
	if err != nil {
		return nil, err
	}
	var reply any
	err = mgr.ExecuteEvent(ctx, oid, func(wctx life.Context) error {
		var handlerErr error
		reply, handlerErr = handler(wctx, req)
		return handlerErr
	})
	return reply, err
}
