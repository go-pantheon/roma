package workshop

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/job"
	"github.com/go-pantheon/roma/mercury/internal/worker"
	"golang.org/x/sync/errgroup"
)

type Workshop struct {
	logger *slog.Logger
	Name   string
	Jobs   []*job.Job
	WIDs   []int64
}

func NewWorkshop(name string, logger *slog.Logger) *Workshop {
	ws := &Workshop{
		logger: logger,
		Name:   name,
		Jobs:   make([]*job.Job, 0, 16),
	}

	firstWID := core.AppConf().FirstUid

	for i := range core.AppConf().WorkerCount {
		ws.WIDs = append(ws.WIDs, firstWID+i)
	}

	return ws
}

func (ws *Workshop) AddJob(js ...*job.Job) {
	ws.Jobs = append(ws.Jobs, js...)

	for _, j := range js {
		ws.logger.Info("workshop added job", "workshop", ws.Name, "job", j.T)
	}
}

func (ws *Workshop) Run(ctx context.Context) error {
	delay := func() time.Duration {
		return core.AppConf().LoginInterval.AsDuration() + time.Duration(rand.Int63n(2000))*time.Millisecond
	}
	return runSessions(ctx, ws.WIDs, delay, func(session context.Context, uid int64) error {
		w := worker.NewWorker(uid, ws.logger)
		start := time.Now()
		if err := w.RunSession(session, ws.Jobs); err != nil {
			return err
		}
		w.Log().InfoContext(session, "worker completed", "uid", uid, "duration", time.Since(start))
		return nil
	})
}

func runSessions(ctx context.Context, ids []int64, delay func() time.Duration, run func(context.Context, int64) error) error {
	group, batch := errgroup.WithContext(ctx)
	for i, id := range ids {
		if i > 0 {
			select {
			case <-batch.Done():
			case <-time.After(delay()):
			}
		}
		if batch.Err() != nil {
			break
		}
		group.Go(func() error {
			err := xsync.Run(func() error { return run(batch, id) })
			if err != nil {
				return fmt.Errorf("worker %d: %w", id, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}
