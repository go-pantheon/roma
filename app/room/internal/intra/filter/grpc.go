package filter

import (
	"context"

	"github.com/go-kratos/kratos/v3/middleware"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/room/admin/room/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GrpcFilter struct{}

func NewGrpcFilter() *GrpcFilter {
	return &GrpcFilter{}
}

func (*GrpcFilter) Server() middleware.Middleware {
	return checkAdmin
}

func checkAdmin(handler middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		if _, admin := req.(*adminv1.GetByIdRequest); admin && !life.IsInnerContext(ctx) {
			return nil, status.Error(codes.PermissionDenied, "room admin read requires an internal caller")
		}
		return handler(ctx, req)
	}
}
