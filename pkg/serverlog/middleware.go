package serverlog

import (
	"context"
	"log/slog"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
	httpstatus "github.com/go-kratos/kratos/v3/transport/http/status"
	"google.golang.org/grpc/codes"
)

const (
	ComponentHTTP    = "http"
	ComponentGRPC    = "grpc"
	OperationUnknown = "unknown"

	requestMessage = "server request"
	panicMessage   = "panic recovered"
)

// AllowOperations builds an immutable lookup set of formally registered operation names.
func AllowOperations(ops ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		if op != "" {
			set[op] = struct{}{}
		}
	}
	return set
}

func validateComponent(component string) string {
	switch component {
	case ComponentHTTP, ComponentGRPC:
		return component
	default:
		panic("serverlog: invalid component")
	}
}

func resolveLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.Default()
	}
	return logger
}

func resolveOperation(ctx context.Context, allowed map[string]struct{}) string {
	info, ok := transport.FromServerContext(ctx)
	if !ok || info == nil {
		return OperationUnknown
	}
	op := info.Operation()
	if _, known := allowed[op]; known {
		return op
	}
	return OperationUnknown
}

func logSummary(
	ctx context.Context,
	logger *slog.Logger,
	level slog.Level,
	msg, component, operation string,
	code int64,
	latency time.Duration,
) {
	logger.LogAttrs(ctx, level, msg,
		slog.String("kind", "server"),
		slog.String("component", component),
		slog.String("operation", operation),
		slog.Int64("code", code),
		slog.Float64("latency", latency.Seconds()),
	)
}

// Recovery catches panics without logging panic values, request payloads, or
// stack traces, returning recovery.ErrUnknownRequest while emitting a sanitized
// panic diagnostic with request summary fields.
func Recovery(logger *slog.Logger, component string, allowedOps map[string]struct{}) middleware.Middleware {
	component = validateComponent(component)
	logger = resolveLogger(logger)

	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (reply any, err error) {
			start := time.Now()
			panicking := true
			defer func() {
				if r := recover(); r != nil || panicking {
					err = recovery.ErrUnknownRequest
					logSummary(
						ctx,
						logger,
						slog.LevelError,
						panicMessage,
						component,
						resolveOperation(ctx, allowedOps),
						int64(recovery.ErrUnknownRequest.Code),
						time.Since(start),
					)
				}
			}()

			reply, err = handler(ctx, req)
			panicking = false
			return reply, err
		}
	}
}

// Request logs only sanitized server request summary attributes (kind,
// component, known operation, HTTP-mapped code, latency in seconds) and
// preserves the original reply and error chain.
func Request(logger *slog.Logger, component string, allowedOps map[string]struct{}) middleware.Middleware {
	component = validateComponent(component)
	logger = resolveLogger(logger)

	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			start := time.Now()
			reply, err := handler(ctx, req)

			code := int64(httpstatus.FromGRPCCode(codes.OK))
			level := slog.LevelInfo
			if err != nil {
				level = slog.LevelError
				if se := kerrors.FromError(err); se != nil {
					code = int64(se.Code)
				}
			}

			logSummary(
				ctx,
				logger,
				level,
				requestMessage,
				component,
				resolveOperation(ctx, allowedOps),
				code,
				time.Since(start),
			)
			return reply, err
		}
	}
}
