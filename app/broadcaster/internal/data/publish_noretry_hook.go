package data

import (
	"context"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

type publishBatchRecorderKey struct{}

type publishCmdOutcome struct {
	seen bool
	err  error
}

type publishBatchRecorder struct {
	mu      sync.Mutex
	entries map[*redis.IntCmd]*publishCmdOutcome
}

func newPublishBatchRecorder(cmds []*redis.IntCmd) *publishBatchRecorder {
	entries := make(map[*redis.IntCmd]*publishCmdOutcome, len(cmds))
	for _, cmd := range cmds {
		if cmd != nil {
			entries[cmd] = &publishCmdOutcome{}
		}
	}
	return &publishBatchRecorder{entries: entries}
}

func withPublishBatchRecorder(ctx context.Context, rec *publishBatchRecorder) context.Context {
	return context.WithValue(ctx, publishBatchRecorderKey{}, rec)
}

func (r *publishBatchRecorder) recordFirst(out *publishCmdOutcome, err error) {
	r.mu.Lock()
	if !out.seen {
		out.seen = true
		out.err = err
	}
	r.mu.Unlock()
}

func (r *publishBatchRecorder) lookup(cmd *redis.IntCmd) (seen bool, err error) {
	out, ok := r.entries[cmd]
	if !ok {
		return false, nil
	}
	r.mu.Lock()
	seen, err = out.seen, out.err
	r.mu.Unlock()
	return seen, err
}

// A lost reply can follow an accepted PUBLISH. Keep the original command
// for result decoding, but prevent go-redis from replaying the pipeline.
type publishNoRetryCmd struct {
	redis.Cmder
	rec *publishBatchRecorder
	out *publishCmdOutcome
}

func (publishNoRetryCmd) NoRetry() bool {
	return true
}

func (c publishNoRetryCmd) SetErr(err error) {
	if c.rec != nil && c.out != nil {
		c.rec.recordFirst(c.out, err)
	}
	c.Cmder.SetErr(err)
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

		rec, _ := ctx.Value(publishBatchRecorderKey{}).(*publishBatchRecorder)
		wrapped := make([]redis.Cmder, len(cmds))
		for i, cmd := range cmds {
			w := publishNoRetryCmd{Cmder: cmd, rec: rec}
			if c, ok := cmd.(*redis.IntCmd); ok && rec != nil {
				w.out = rec.entries[c]
			}
			wrapped[i] = w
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
