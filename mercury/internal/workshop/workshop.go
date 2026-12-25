package workshop

import (
	"context"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/job"
	"github.com/go-pantheon/roma/mercury/internal/worker"
)

type Workshop struct {
	xsync.Stoppable

	logger  *slog.Logger
	Name    string
	Jobs    []*job.Job
	WIDs    []int64
	Workers map[int64]*worker.Worker
}

func NewWorkshop(name string, logger *slog.Logger) *Workshop {
	ws := &Workshop{
		Stoppable: xsync.NewStopper(10 * time.Second),
		logger:    logger,
		Name:      name,
		Jobs:      make([]*job.Job, 0, 16),
		Workers:   make(map[int64]*worker.Worker, core.AppConf().WorkerCount),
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
	var wg sync.WaitGroup

	for _, wid := range ws.WIDs {
		if _, ok := ws.Workers[wid]; ok {
			continue
		}

		w := worker.NewWorker(wid, ws.logger)
		ws.Workers[w.UID()] = w

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			wg.Add(1)

			xsync.Go("workshop.Run", func() error {
				defer wg.Done()

				st := time.Now()

				if err := w.Start(ctx, ws.Jobs); err != nil {
					return errors.Wrapf(err, "[worker-%d] start failed", w.UID())
				}

				w.Log().InfoContext(ctx, "worker started", "uid", w.UID(), "start_at", st.Format("15:04:05"))

				w.WaitStopped()

				w.Log().InfoContext(ctx, "worker completed", "uid", w.UID(), "duration", time.Since(st))

				return nil
			})

			time.Sleep(core.AppConf().LoginInterval.AsDuration() + time.Duration(rand.Int63n(2000)*int64(time.Millisecond)))
		}
	}

	wg.Wait()

	return nil
}

func (ws *Workshop) Stop(ctx context.Context) (err error) {
	return ws.TurnOff(func() error {
		var wg sync.WaitGroup

		var (
			safeErr = errors.NewSafeJoinError()
		)

		for _, w := range ws.Workers {
			wg.Add(1)

			xsync.Go("workshop.Stop", func() error {
				defer wg.Done()

				if werr := w.Stop(ctx); werr != nil {
					safeErr.Join(werr)
				}

				return nil
			})
		}

		wg.Wait()

		if safeErr.HasError() {
			err = errors.Join(err, safeErr)
		}

		return err
	})
}
