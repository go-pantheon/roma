package data

import (
	"context"
	"log/slog"

	servicev1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/universe/constants"
)

type PushRepo struct {
	publisher *broadcaster.Publisher
	log       *slog.Logger
}

func NewPushRepo(publisher *broadcaster.Publisher, logger *slog.Logger) *PushRepo {
	return &PushRepo{
		publisher: publisher,
		log:       logger.With("module", "universe/data/push"),
	}
}

func (r *PushRepo) Push(c context.Context, uid int64, proto *servicev1.PushBody) error {
	return r.Pushs(c, uid, []*servicev1.PushBody{proto})
}

func (r *PushRepo) Pushs(c context.Context, uid int64, protos []*servicev1.PushBody) error {
	ctx, cancel := context.WithTimeout(c, constants.WorkerPushTimeout)
	defer cancel()

	err := r.publisher.Push(ctx, uid, protos)
	if err != nil {
		r.log.ErrorContext(ctx, "push failed", "uid", uid, "error", err)
		return err
	}

	r.log.DebugContext(ctx, "push success", "uid", uid)
	return nil
}

func (r *PushRepo) Multicast(c context.Context, uids []int64, proto *servicev1.PushBody) error {
	return r.Multicasts(c, uids, []*servicev1.PushBody{proto})
}

func (r *PushRepo) Multicasts(c context.Context, uids []int64, protos []*servicev1.PushBody) error {
	ctx, cancel := context.WithTimeout(c, constants.WorkerPushTimeout)
	defer cancel()

	err := r.publisher.Multicast(ctx, uids, protos)
	if err != nil {
		r.log.ErrorContext(ctx, "multicast failed", "uids", uids, "error", err)
		return err
	}

	r.log.DebugContext(ctx, "multicast success", "uid_count", len(uids))
	return nil
}

func (r *PushRepo) Broadcast(c context.Context, proto *servicev1.PushBody) error {
	return r.Broadcasts(c, []*servicev1.PushBody{proto})
}

func (r *PushRepo) Broadcasts(c context.Context, protos []*servicev1.PushBody) error {
	ctx, cancel := context.WithTimeout(c, constants.WorkerPushTimeout)
	defer cancel()

	err := r.publisher.Broadcast(ctx, protos)
	if err != nil {
		r.log.ErrorContext(ctx, "broadcast failed", "error", err)
		return err
	}

	r.log.DebugContext(ctx, "broadcast success")
	return nil
}
