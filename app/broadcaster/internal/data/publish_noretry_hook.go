package data

import (
	"context"
	"strings"

	"github.com/redis/go-redis/v9"
)

// A lost reply can follow an accepted PUBLISH. Keep the original command
// for result decoding, but prevent go-redis from replaying the pipeline.
type publishNoRetryCmd struct {
	redis.Cmder
}

func (publishNoRetryCmd) NoRetry() bool {
	return true
}

type publishPipelineNoRetryHook struct{}

func (publishPipelineNoRetryHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (publishPipelineNoRetryHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

func (publishPipelineNoRetryHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if !isPurePublishPipeline(cmds) {
			return next(ctx, cmds)
		}

		wrapped := make([]redis.Cmder, len(cmds))
		for i, cmd := range cmds {
			wrapped[i] = publishNoRetryCmd{Cmder: cmd}
		}

		return next(ctx, wrapped)
	}
}

// NoRetry applies to a whole pipeline. Only the broadcaster's dedicated
// publication batches opt in, leaving other pipeline policies unchanged.
func isPurePublishPipeline(cmds []redis.Cmder) bool {
	if len(cmds) == 0 {
		return false
	}

	for _, cmd := range cmds {
		if cmd == nil || !strings.EqualFold(cmd.Name(), "publish") {
			return false
		}
	}

	return true
}
