package broadcaster

import (
	"context"
	"strings"

	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	servicev1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
	grpcmd "google.golang.org/grpc/metadata"
)

type Publisher struct {
	conn servicev1.PushServiceClient
}

func NewPublisher(conn *Conn) *Publisher {
	return &Publisher{
		conn: servicev1.NewPushServiceClient(conn.ClientConnInterface),
	}
}

// Kratos forwards client metadata before server metadata. Reject conflicting
// colors before the picker and the request body can disagree.
func requestColor(ctx context.Context) (string, error) {
	color := xcontext.Color(ctx)
	if strings.TrimSpace(color) == "" {
		return "", errors.New("missing broadcaster color")
	}
	server, _ := metadata.FromServerContext(ctx)
	client, _ := metadata.FromClientContext(ctx)
	outgoing, _ := grpcmd.FromOutgoingContext(ctx)
	for _, values := range [][]string{
		server.Values(xcontext.CtxColor),
		client.Values(xcontext.CtxColor),
		outgoing.Get(xcontext.CtxColor),
	} {
		for _, value := range values {
			if value != color {
				return "", errors.New("conflicting broadcaster colors")
			}
		}
	}
	return color, nil
}

func (c *Publisher) Push(ctx context.Context, uid int64, bodies []*servicev1.PushBody) error {
	color, err := requestColor(ctx)
	if err != nil {
		return err
	}
	req := &servicev1.PushRequest{
		Color:  color,
		Uid:    uid,
		Bodies: bodies,
	}

	_, err = c.conn.Push(ctx, req)
	if err != nil {
		return errors.Wrapf(err, "push message failed for uid=%d", uid)
	}

	return nil
}

func (c *Publisher) Multicast(ctx context.Context, uids []int64, bodies []*servicev1.PushBody) error {
	return errors.Wrap(c.multicast(ctx, uids, bodies), "multicast message failed")
}

// MulticastWithReport returns publication counts even on partial failure.
// A missing or invalid trailer yields multicast.ErrUnavailable without a retry.
func (c *Publisher) MulticastWithReport(ctx context.Context, uids []int64, bodies []*servicev1.PushBody) (multicast.Report, error) {
	var trailer grpcmd.MD
	err := c.multicast(ctx, uids, bodies, grpc.Trailer(&trailer))
	return multicast.Parse(trailer, len(uids), err)
}

func (c *Publisher) multicast(ctx context.Context, uids []int64, bodies []*servicev1.PushBody, opts ...grpc.CallOption) error {
	color, err := requestColor(ctx)
	if err != nil {
		return err
	}
	_, err = c.conn.Multicast(ctx, &servicev1.MulticastRequest{
		Color: color, Uids: uids, Bodies: bodies,
	}, opts...)
	return err
}

func (c *Publisher) Broadcast(ctx context.Context, bodies []*servicev1.PushBody) error {
	return errors.Wrap(c.broadcast(ctx, bodies), "broadcast message failed")
}

// BroadcastWithReport returns ordered per-gate statuses for direct-gate broadcast.
// A missing, malformed, or contradictory trailer yields downlink.ErrUnavailable without a retry.
func (c *Publisher) BroadcastWithReport(ctx context.Context, bodies []*servicev1.PushBody) (downlink.Report, error) {
	var trailer grpcmd.MD
	err := c.broadcast(ctx, bodies, grpc.Trailer(&trailer))
	return downlink.ParseReport(trailer, err)
}

func (c *Publisher) broadcast(ctx context.Context, bodies []*servicev1.PushBody, opts ...grpc.CallOption) error {
	color, err := requestColor(ctx)
	if err != nil {
		return err
	}
	_, err = c.conn.Broadcast(ctx, &servicev1.BroadcastRequest{
		Color:  color,
		Sid:    xcontext.SIDOrZero(ctx),
		Bodies: bodies,
	}, opts...)
	return err
}
