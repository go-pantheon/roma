package domain

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"google.golang.org/protobuf/proto"
)

const (
	broadcastTopic = "gate.broadcast.message"
)

var ErrInvalidAnnouncement = stderrors.New("invalid public announcement")

type PubDomain struct {
	pubsub         *data.PubSubManager
	routeTable     *core.RouteTableManager
	dispatcher     *data.GateDispatcher
	logger         *slog.Logger
	legacyWarnOnce sync.Once
}

func NewPubDomain(pubsub *data.PubSubManager, routeTable *core.RouteTableManager, dispatcher *data.GateDispatcher, logger *slog.Logger) *PubDomain {
	return &PubDomain{
		pubsub:     pubsub,
		routeTable: routeTable,
		dispatcher: dispatcher,
		logger:     logger,
	}
}

func (r *PubDomain) DirectBroadcastEnabled() bool {
	return r.dispatcher.Enabled()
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
	if r.DirectBroadcastEnabled() {
		_, err := r.BroadcastWithReport(ctx, color, sid, bodies)
		return err
	}
	r.legacyWarnOnce.Do(func() {
		if r.logger != nil {
			r.logger.Warn("legacy Redis public broadcast is deprecated; prefer PANTHEON_BROADCAST_DISCOVERY=1")
		}
	})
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

func (r *PubDomain) BroadcastWithReport(ctx context.Context, color string, sid int64, bodies []*v1.PushBody) (downlink.Report, error) {
	if !r.DirectBroadcastEnabled() {
		return downlink.Report{}, errors.New("direct gate broadcast is not enabled")
	}
	body, err := downlink.ValidateAnnouncement(color, sid, bodies)
	if err != nil {
		return downlink.Report{}, fmt.Errorf("%w: %w", ErrInvalidAnnouncement, err)
	}
	report, err := r.dispatcher.BroadcastWithError(ctx, color, sid, body)
	if err != nil {
		return downlink.Report{}, err
	}
	if !report.AllAccepted() {
		return report, errors.New("direct gate broadcast incomplete")
	}
	return report, nil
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
