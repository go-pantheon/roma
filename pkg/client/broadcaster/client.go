package broadcaster

import (
	"context"
	"strconv"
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

type targetSIDKey struct{}

type targetSIDValue struct {
	sid      int64
	conflict bool
}

// WithTargetSID attaches the broadcaster routing server ID to ctx for
// multi-SID broadcaster discovery and server admission. It is distinct from
// xcontext.CtxSID, which carries the static announcement target SID in
// BroadcastRequest.
func WithTargetSID(ctx context.Context, sid int64) context.Context {
	if prev, ok := ctx.Value(targetSIDKey{}).(targetSIDValue); ok {
		if prev.conflict || prev.sid != sid {
			return context.WithValue(ctx, targetSIDKey{}, targetSIDValue{conflict: true})
		}
		return ctx
	}
	return context.WithValue(ctx, targetSIDKey{}, targetSIDValue{sid: sid})
}

type Publisher struct {
	conn     servicev1.PushServiceClient
	multiSID bool
}

func NewPublisher(conn *Conn) *Publisher {
	return &Publisher{
		conn:     servicev1.NewPushServiceClient(conn.ClientConnInterface),
		multiSID: conn.multiSID,
	}
}

// Kratos forwards client metadata before server metadata. Reject conflicting
// colors before the picker and the request body can disagree.
func requestColor(ctx context.Context) (string, error) {
	color := xcontext.Color(ctx)
	if strings.TrimSpace(color) == "" || strings.TrimSpace(color) != color {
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
		if len(values) > 1 {
			return "", errors.New("duplicate broadcaster colors")
		}
		for _, value := range values {
			if value != color {
				return "", errors.New("conflicting broadcaster colors")
			}
		}
	}
	return color, nil
}

func (c *Publisher) prepareCall(ctx context.Context) (context.Context, string, error) {
	color, err := requestColor(ctx)
	if err != nil {
		return nil, "", err
	}
	server, _ := metadata.FromServerContext(ctx)
	client, _ := metadata.FromClientContext(ctx)
	outgoing, hasOutgoing := grpcmd.FromOutgoingContext(ctx)
	hasPreExistingSIDHeader := len(server.Values(BroadcasterSIDHeader)) > 0 ||
		len(client.Values(BroadcasterSIDHeader)) > 0 ||
		len(outgoing.Get(BroadcasterSIDHeader)) > 0

	target, hasTarget := ctx.Value(targetSIDKey{}).(targetSIDValue)
	if !c.multiSID {
		if hasTarget || hasPreExistingSIDHeader {
			return nil, "", errors.New("broadcaster routing sid requires multi-sid mode")
		}
		return ctx, color, nil
	}
	if !hasTarget || target.conflict || target.sid <= 0 {
		return nil, "", errors.New("missing or invalid broadcaster routing sid")
	}
	if hasPreExistingSIDHeader {
		return nil, "", errors.New("unexpected pre-existing broadcaster routing sid metadata")
	}
	var outMD grpcmd.MD
	if hasOutgoing {
		outMD = outgoing.Copy()
	} else {
		outMD = grpcmd.MD{}
	}
	outMD.Set(BroadcasterSIDHeader, strconv.FormatInt(target.sid, 10))
	return grpcmd.NewOutgoingContext(ctx, outMD), color, nil
}

func (c *Publisher) Push(ctx context.Context, uid int64, bodies []*servicev1.PushBody) error {
	callCtx, color, err := c.prepareCall(ctx)
	if err != nil {
		return err
	}
	req := &servicev1.PushRequest{
		Color:  color,
		Uid:    uid,
		Bodies: bodies,
	}

	_, err = c.conn.Push(callCtx, req)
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
	callCtx, color, err := c.prepareCall(ctx)
	if err != nil {
		return err
	}
	_, err = c.conn.Multicast(callCtx, &servicev1.MulticastRequest{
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
	callCtx, color, err := c.prepareCall(ctx)
	if err != nil {
		return err
	}
	_, err = c.conn.Broadcast(callCtx, &servicev1.BroadcastRequest{
		Color:  color,
		Sid:    xcontext.SIDOrZero(ctx),
		Bodies: bodies,
	}, opts...)
	return err
}
