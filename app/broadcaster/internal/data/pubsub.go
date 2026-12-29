package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
)

type PubSubMessage struct {
	Data []byte `json:"data"`
	Obj  int64  `json:"obj"`
	Mod  int32  `json:"mod"`
	Seq  int32  `json:"seq"`
}

type PubSubManager struct {
	redis  redis.UniversalClient
	logger *slog.Logger
}

func NewPubSubManager(rdb redis.UniversalClient, logger *slog.Logger) *PubSubManager {
	return &PubSubManager{
		redis:  rdb,
		logger: logger,
	}
}

func (p *PubSubManager) Publish(ctx context.Context, topic string, data []byte) error {
	report, err := p.PublishBatch(ctx, map[string][]byte{topic: data})
	if err == nil {
		return nil
	}
	if report.Unknown == 1 {
		return fmt.Errorf("publish outcome unknown: %w", err)
	}
	return err
}

func (p *PubSubManager) BatchPublish(ctx context.Context, topics []string, data []byte) error {
	pipe := p.redis.Pipeline()
	for _, topic := range topics {
		pipe.Publish(ctx, topic, data)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (p *PubSubManager) BatchPublishForEach(ctx context.Context, f func(pipe redis.Pipeliner) error) error {
	pipe := p.redis.Pipeline()
	if err := f(pipe); err != nil {
		return err
	}
	_, err := pipe.Exec(ctx)
	return err
}

// PublishBatch publishes one message per endpoint in a single pure PUBLISH
// pipeline and returns per-endpoint confirmation counts (leaving Missing zero).
func (p *PubSubManager) PublishBatch(ctx context.Context, payloads map[string][]byte) (multicast.Report, error) {
	if len(payloads) == 0 {
		return multicast.Report{}, nil
	}

	topics := slices.Sorted(maps.Keys(payloads))
	pipe := p.redis.Pipeline()
	cmds := make([]*redis.IntCmd, 0, len(topics))
	for _, topic := range topics {
		cmd := pipe.Publish(ctx, topic, payloads[topic])
		if cmd == nil {
			return multicast.Report{}, errors.New("nil publish command")
		}
		if err := cmd.Err(); err != nil {
			return multicast.Report{}, err
		}
		cmds = append(cmds, cmd)
	}

	rec := newPublishBatchRecorder(cmds)
	_, execErr := pipe.Exec(withPublishBatchRecorder(ctx, rec))

	return rec.report(cmds, execErr)
}

// go-redis may stamp an earlier success with a later transport error.
// Only the initial decode proves confirmation in a failed pipeline.
func (r *publishBatchRecorder) report(cmds []*redis.IntCmd, execErr error) (multicast.Report, error) {
	var report multicast.Report
	firstErr := execErr
	for _, cmd := range cmds {
		seen, err := r.lookup(cmd)
		if !seen {
			err = cmd.Err()
			if err == nil && execErr != nil {
				report.Unknown++
				continue
			}
		}
		if err == nil && cmd.Val() < 0 {
			err = errors.New("invalid negative subscriber count")
		}
		var rejection redis.Error
		switch {
		case err == nil:
			report.Confirmed++
		case !errors.Is(err, redis.Nil) && errors.As(err, &rejection):
			report.Rejected++
		default:
			report.Unknown++
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil && report.Confirmed == len(cmds) {
		return multicast.Report{Unknown: len(cmds)}, firstErr
	}
	return report, firstErr
}
