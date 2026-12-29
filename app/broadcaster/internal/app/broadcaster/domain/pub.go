package domain

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/multicast"
	"google.golang.org/protobuf/proto"
)

const (
	broadcastTopic = "gate.broadcast.message"
)

type PubDomain struct {
	pubsub     *data.PubSubManager
	routeTable *core.RouteTableManager
	logger     *slog.Logger
}

func NewPubDomain(pubsub *data.PubSubManager, routeTable *core.RouteTableManager, logger *slog.Logger) *PubDomain {
	return &PubDomain{
		pubsub:     pubsub,
		routeTable: routeTable,
		logger:     logger,
	}
}

func (r *PubDomain) Push(ctx context.Context, uid int64, color string, bodies []*v1.PushBody) error {
	endpoint, err := r.routeTable.CurrentEndpoint(ctx, uid, color)
	if err != nil {
		return errors.Wrap(err, "failed to get endpoints")
	}

	if endpoint == "" {
		return errors.New("no push route")
	}
	msg := toPushMessage(uid, bodies)

	bytes, err := proto.Marshal(msg)
	if err != nil {
		return errors.Wrap(err, "failed to marshal push message")
	}

	return r.pubsub.Publish(ctx, endpoint, bytes)
}

func (r *PubDomain) Broadcast(ctx context.Context, color string, sid int64, bodies []*v1.PushBody) error {
	msg := toBroadcastMessage(color, sid, bodies)
	bytes, err := proto.Marshal(msg)
	if err != nil {
		return errors.Wrap(err, "failed to marshal push message")
	}

	if err := r.pubsub.Publish(ctx, broadcastTopic, bytes); err != nil {
		return errors.Wrap(err, "failed to publish push message")
	}

	return nil
}

func (r *PubDomain) Multicast(ctx context.Context, uids []int64, color string, bodies []*v1.PushBody) error {
	_, err := r.MulticastWithReport(ctx, uids, color, bodies)
	return err
}

func (r *PubDomain) MulticastWithReport(ctx context.Context, uids []int64, color string, bodies []*v1.PushBody) (multicast.Report, error) {
	topics, err := r.routeTable.GetEndpoints(ctx, uids, color)
	if err != nil {
		return multicast.Report{}, errors.Wrap(err, "failed to get endpoints")
	}
	if len(topics) == 0 {
		return multicast.Report{Missing: len(uids)}, errors.New("no multicast routes")
	}
	missing := len(uids)
	payloads := make(map[string][]byte, len(topics))
	for topic, group := range topics {
		payload, err := proto.Marshal(toMulticastMessage(group, bodies))
		if err != nil {
			return multicast.Report{}, errors.Wrap(err, "failed to marshal push message")
		}
		missing -= len(group)
		payloads[topic] = payload
	}
	report, err := r.pubsub.PublishBatch(ctx, payloads)
	if report.Confirmed+report.Rejected+report.Unknown == len(payloads) {
		report.Missing = missing
	} else {
		if err == nil {
			err = multicast.ErrUnavailable
		}
		return multicast.Report{}, err
	}
	return report, err
}

func toMulticastMessage(uids []int64, bodies []*v1.PushBody) (msg *v1.PushMessage) {
	return &v1.PushMessage{
		Uids:   uids,
		Bodies: bodies,
	}
}

func toBroadcastMessage(color string, sid int64, bodies []*v1.PushBody) (msg *v1.PushMessage) {
	return &v1.PushMessage{
		Color:  color,
		Sid:    sid,
		Bodies: bodies,
	}
}

func toPushMessage(uid int64, bodies []*v1.PushBody) (msg *v1.PushMessage) {
	return &v1.PushMessage{
		Uids:   []int64{uid},
		Bodies: bodies,
	}
}
