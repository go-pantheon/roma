package server

import (
	"context"
	nethttp "net/http"

	kratosmd "github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/pkg/startup"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const BroadcasterSIDHeader = "pantheon-broadcaster-sid"

type coloredRequest interface {
	GetColor() string
}

func rejectHTTPMultiSID(nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusNotImplemented)
	})
}

func singleServerGuard() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if md, ok := grpcmd.FromIncomingContext(ctx); ok && len(md.Get(BroadcasterSIDHeader)) > 0 {
				return nil, status.Error(codes.PermissionDenied, "broadcaster routing sid header forbidden in single-server mode")
			}
			if smd, ok := kratosmd.FromServerContext(ctx); ok && len(smd.Values(BroadcasterSIDHeader)) > 0 {
				return nil, status.Error(codes.PermissionDenied, "broadcaster routing sid header forbidden in single-server mode")
			}
			return next(ctx, req)
		}
	}
}

func multiSIDGuard(scope core.Scope) middleware.Middleware {
	validScope := scope.Validate() == nil
	wantSID := scope.SID.Int64()
	wantColor := scope.Color
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if !validScope {
				return nil, status.Error(codes.PermissionDenied, "invalid broadcaster server scope")
			}
			md, ok := grpcmd.FromIncomingContext(ctx)
			if !ok {
				return nil, status.Error(codes.PermissionDenied, "missing broadcaster routing metadata")
			}
			smd, hasServerMD := kratosmd.FromServerContext(ctx)

			sidVal, ok := singleIncomingHeader(md, smd, hasServerMD, BroadcasterSIDHeader)
			if !ok {
				return nil, status.Error(codes.PermissionDenied, "invalid broadcaster server id metadata")
			}
			incomingSID, err := startup.ParseCanonicalPositiveSID(sidVal)
			if err != nil {
				return nil, status.Error(codes.PermissionDenied, "invalid broadcaster server id metadata")
			}
			if incomingSID != wantSID {
				return nil, status.Error(codes.PermissionDenied, "broadcaster server id mismatch")
			}

			colorVal, ok := singleIncomingHeader(md, smd, hasServerMD, xcontext.CtxColor)
			if !ok || colorVal != wantColor {
				return nil, status.Error(codes.PermissionDenied, "broadcaster color mismatch")
			}

			colored, ok := req.(coloredRequest)
			if !ok || colored == nil || colored.GetColor() != wantColor {
				return nil, status.Error(codes.PermissionDenied, "conflicting broadcaster request color")
			}

			return next(ctx, req)
		}
	}
}

func singleIncomingHeader(md grpcmd.MD, smd kratosmd.Metadata, hasServerMD bool, key string) (string, bool) {
	vals := md.Get(key)
	if len(vals) != 1 {
		return "", false
	}
	if hasServerMD {
		srvVals := smd.Values(key)
		if len(srvVals) > 0 && (len(srvVals) != 1 || srvVals[0] != vals[0]) {
			return "", false
		}
	}
	return vals[0], true
}
