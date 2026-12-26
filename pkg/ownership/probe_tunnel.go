package ownership

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	playerpb "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	roompb "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const probeHeader = "pantheon-probe"

type probeKey struct{}
type probeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *probeStream) Context() context.Context { return s.ctx }

// ProbeContext only supplies the listener's node. The registered Tunnel
// method must accept the stream and perform the exchange itself.
func ProbeContext(node Node) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if len(metadata.ValueFromIncomingContext(ss.Context(), probeHeader)) != 0 {
			ss = &probeStream{ss, context.WithValue(ss.Context(), probeKey{}, node)}
		}
		return handler(srv, ss)
	}
}

// TunnelProbe runs after the normal gate and color checks, before binding.
// Marked streams never fall through to business dispatch, even on error.
func TunnelProbe(stream grpc.ServerStream) (bool, error) {
	ctx := stream.Context()
	ids := metadata.ValueFromIncomingContext(ctx, probeHeader)
	if len(ids) == 0 {
		return false, nil
	}
	n, _ := ctx.Value(probeKey{}).(*boot)
	until, bounded := ctx.Deadline()
	if n == nil || len(ids) != 1 || !bounded || time.Until(until) > time.Second || !n.Valid() {
		return true, status.Error(codes.FailedPrecondition, "invalid probe context")
	}
	switch s := stream.(type) {
	case playerpb.TunnelService_TunnelServer:
		in, err := s.Recv()
		if err != nil {
			return true, err
		}
		if !proto.Equal(in, &playerpb.TunnelRequest{Data: in.GetData()}) {
			return true, status.Error(codes.InvalidArgument, "invalid player probe")
		}
		out, err := n.probeReply(stream, ids[0], "roma.player.service", in.Data, &playerpb.TunnelRequest{})
		if err != nil {
			return true, err
		}
		return true, s.Send(&playerpb.TunnelResponse{Data: out})
	case roompb.TunnelService_TunnelServer:
		in, err := s.Recv()
		if err != nil {
			return true, err
		}
		if !proto.Equal(in, &roompb.TunnelRequest{Data: in.GetData()}) {
			return true, status.Error(codes.InvalidArgument, "invalid room probe")
		}
		out, err := n.probeReply(stream, ids[0], "roma.room.service", in.Data, &roompb.TunnelRequest{})
		if err != nil {
			return true, err
		}
		return true, s.Send(&roompb.TunnelResponse{Data: out})
	default:
		return true, status.Error(codes.InvalidArgument, "unknown probe service")
	}
}

func (n *boot) probeIdentity(ctx context.Context, identity, service string) (clientv3.LeaseID, bool) {
	md, _ := metadata.FromIncomingContext(ctx)
	parts := strings.SplitN(identity, "/", 5)
	if len(parts) != 5 || !segment(parts[0]) || parts[1] != service || !segment(parts[2]) || !segment(parts[3]) ||
		n.prefix != "/pantheon/boots/"+parts[0]+"/"+service+"/"+parts[2]+"/" {
		return 0, false
	}
	colors, roles := md.Get(xcontext.CtxColor), md.Get(xcontext.CtxStatus)
	if len(colors) != 1 || colors[0] != parts[2] || len(roles) != 1 || roles[0] != "1" ||
		len(md.Get(xcontext.CtxUID))+len(md.Get(xcontext.CtxOID))+len(md.Get(xcontext.CtxSID)) != 0 {
		return 0, false
	}
	id, err := strconv.ParseInt(parts[4], 10, 64)
	return clientv3.LeaseID(id), err == nil && id != 0 && strconv.FormatInt(id, 10) == parts[4]
}

func (n *boot) probeReply(stream grpc.ServerStream, identity, service string, nonce []byte, extra proto.Message) ([]byte, error) {
	ctx := stream.Context()
	lease, ok := n.probeIdentity(ctx, identity, service)
	if !ok || len(nonce) == 0 || len(nonce) > 64 {
		return nil, status.Error(codes.InvalidArgument, "invalid probe identity or nonce")
	}
	// Janus half-closes after one frame. Reject trailing business payloads.
	if err := stream.RecvMsg(extra); !errors.Is(err, io.EOF) {
		return nil, status.Error(codes.InvalidArgument, "expected one probe frame")
	}
	key := "/pantheon/challenges/" + strings.TrimPrefix(n.prefix, "/pantheon/boots/") + n.id
	source := "/pantheon/observers/" + identity
	// A stale challenge or observer outage cannot establish tunnel failure.
	read, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	tx, err := n.client.Txn(read).If(
		clientv3.Compare(clientv3.LeaseValue(source), "=", lease),
		clientv3.Compare(clientv3.Value(source), "=", "janus.gate.interface"),
		clientv3.Compare(clientv3.LeaseValue(key), "=", n.lease),
		clientv3.Compare(clientv3.Value(key), "=", string(nonce)),
	).Then(clientv3.OpGet(n.prefix + n.id)).Commit()
	if err != nil || !tx.Succeeded || tx.Header.ClusterId != n.cluster || ctx.Err() != nil || !n.Valid() {
		return nil, status.Error(codes.Aborted, "unconfirmed probe")
	}
	rows := tx.Responses[0].GetResponseRange().Kvs
	if len(rows) != 1 || rows[0].Lease != int64(n.lease) {
		return nil, status.Error(codes.Aborted, "stale boot")
	}
	return []byte(n.id + "/" + string(nonce)), nil
}
