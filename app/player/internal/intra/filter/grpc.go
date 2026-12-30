package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	gamedatav1 "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
	rechargev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/recharge/v1"
	storagev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/user/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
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
		return withAdminRequests(handler, func(ctx context.Context, req any) (any, error) {
			if profileReq, ok := req.(*intrav1.ReadCrossServerSelfProfileRequest); ok {
				if _, err := crossprofile.ValidateIncoming(ctx, profileReq, ""); err != nil {
					return nil, err
				}
				return handler(ctx, req)
			}
			if !life.IsInnerContext(ctx) {
				return handler(ctx, req)
			}
			return executeEvent(ctx, md.mgr, handler, req)
		})
	}
}

// These internal RPCs run without a player. StorageAdmin rejects grants at the service boundary.
func withAdminRequests(handler, next middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		switch req.(type) {
		case *adminv1.GetByIdRequest, *adminv1.UserListRequest,
			*gamedatav1.GetItemListRequest,
			*rechargev1.GetOrderListRequest, *rechargev1.GetOrderByIdRequest,
			*rechargev1.UpdateOrderAckStateByIdRequest,
			*storagev1.AddItemRequest:
			if !life.IsInnerContext(ctx) {
				return nil, status.Error(codes.PermissionDenied, "player admin requires an internal caller")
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
