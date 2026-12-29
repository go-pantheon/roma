package broadcastlog

import (
	"context"
	"log/slog"
	"time"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
)

const (
	RoleServer    = "server"
	RoleClient    = "client"
	TransportHTTP = "http"
	TransportGRPC = "grpc"

	logMessage  = "broadcast request"
	opPush      = "Push"
	opMulticast = "Multicast"
	opBroadcast = "Broadcast"
	opUnknown   = "unknown"
	resultOK    = "ok"
	resultError = "error"
	resultPanic = "panic"
)

func validateRole(role string) string {
	switch role {
	case RoleServer, RoleClient:
		return role
	default:
		panic("broadcastlog: invalid role")
	}
}

func validateTransport(name string) string {
	switch name {
	case TransportHTTP, TransportGRPC:
		return name
	default:
		panic("broadcastlog: invalid transport")
	}
}

func resolveLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.Default()
	}
	return logger
}

func operationName(ctx context.Context, role string) string {
	var (
		tr transport.Transporter
		ok bool
	)
	if role == RoleClient {
		tr, ok = transport.FromClientContext(ctx)
	} else {
		tr, ok = transport.FromServerContext(ctx)
	}
	if !ok || tr == nil {
		return opUnknown
	}
	switch tr.Operation() {
	case v1.PushService_Push_FullMethodName:
		return opPush
	case v1.PushService_Multicast_FullMethodName:
		return opMulticast
	case v1.PushService_Broadcast_FullMethodName:
		return opBroadcast
	default:
		return opUnknown
	}
}

func logRequest(ctx context.Context, logger *slog.Logger, level slog.Level, role, transportName, result string, duration time.Duration) {
	logger.LogAttrs(ctx, level, logMessage,
		slog.String("role", role),
		slog.String("transport", transportName),
		slog.String("operation", operationName(ctx, role)),
		slog.String("result", result),
		slog.Duration("duration", duration),
	)
}

// Recovery catches panics without logging panic values, request payloads, or
// stack traces, returning recovery.ErrUnknownRequest.
func Recovery(logger *slog.Logger, role, transportName string) middleware.Middleware {
	role = validateRole(role)
	transportName = validateTransport(transportName)
	logger = resolveLogger(logger)

	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (reply any, err error) {
			start := time.Now()
			panicking := true
			defer func() {
				if r := recover(); r != nil || panicking {
					err = recovery.ErrUnknownRequest
					logRequest(ctx, logger, slog.LevelError, role, transportName, resultPanic, time.Since(start))
				}
			}()

			reply, err = handler(ctx, req)
			panicking = false
			return reply, err
		}
	}
}

// Request logs only fixed-enum request metadata and duration, preserving the
// original reply and error chain.
func Request(logger *slog.Logger, role, transportName string) middleware.Middleware {
	role = validateRole(role)
	transportName = validateTransport(transportName)
	logger = resolveLogger(logger)

	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			start := time.Now()
			reply, err := handler(ctx, req)
			if err != nil {
				logRequest(ctx, logger, slog.LevelError, role, transportName, resultError, time.Since(start))
				return reply, err
			}
			logRequest(ctx, logger, slog.LevelInfo, role, transportName, resultOK, time.Since(start))
			return reply, nil
		}
	}
}
