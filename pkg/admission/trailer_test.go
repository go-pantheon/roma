package admission

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	player "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	room "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// Supply only the lease and registry answers needed by ownership.Start and
// TunnelProbe. No etcd endpoint, business service or precomputed reply.
type probeRegistry struct {
	pb.KVClient
	clientv3.Lease
}

func (probeRegistry) Grant(_ context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	return &clientv3.LeaseGrantResponse{ResponseHeader: &pb.ResponseHeader{}, ID: 17, TTL: ttl}, nil
}

func (probeRegistry) KeepAliveOnce(context.Context, clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	return &clientv3.LeaseKeepAliveResponse{ResponseHeader: &pb.ResponseHeader{}, ID: 17, TTL: 15}, nil
}

func (probeRegistry) Revoke(context.Context, clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	return &clientv3.LeaseRevokeResponse{}, nil
}

func (probeRegistry) Txn(_ context.Context, req *pb.TxnRequest, _ ...grpc.CallOption) (*pb.TxnResponse, error) {
	tx := &pb.TxnResponse{Header: &pb.ResponseHeader{}, Succeeded: true}
	if req.Success[0].GetRequestPut() != nil { // Boot reservation or challenge rotation.
		return tx, nil
	}
	c := req.Compare
	tx.Succeeded = len(c) == 4 && c[0].GetLease() == 42 && string(c[1].GetValue()) == "janus.gate.interface" &&
		c[2].GetLease() == 17 && string(c[3].GetValue()) == "current"
	row := &pb.RangeResponse{Kvs: []*mvccpb.KeyValue{{Lease: 17}}}
	tx.Responses = []*pb.ResponseOp{{Response: &pb.ResponseOp_ResponseRange{ResponseRange: row}}}
	return tx, nil
}

type roomProbe struct {
	room.UnimplementedTunnelServiceServer
}
type playerProbe struct {
	player.UnimplementedTunnelServiceServer
}

func (roomProbe) Tunnel(s room.TunnelService_TunnelServer) error {
	_, err := ownership.TunnelProbe(s)
	return err
}

func (playerProbe) Tunnel(s player.TunnelService_TunnelServer) error {
	_, err := ownership.TunnelProbe(s)
	return err
}

func TestProbeTrailer(t *testing.T) {
	t.Parallel()
	for _, service := range []string{"roma.room.service", "roma.player.service"} {
		t.Run(service, func(t *testing.T) {
			t.Parallel()
			c := clientv3.NewCtxClient(t.Context())
			c.KV, c.Lease = clientv3.NewKVFromKVClient(probeRegistry{}, c), probeRegistry{}
			node, stop, err := ownership.Start(c, "dev", service, "blue")
			require.NoError(t, err)
			defer stop()
			g := New(node)
			server := grpc.NewServer(grpc.ChainStreamInterceptor(ownership.ProbeContext(node), g.Stream))
			room.RegisterTunnelServiceServer(server, roomProbe{})
			player.RegisterTunnelServiceServer(server, playerProbe{})
			l := bufconn.Listen(1 << 20)
			go func() {
				if err := server.Serve(l); err != nil {
					t.Error(err)
				}
			}()
			defer server.Stop()
			cc, err := grpc.NewClient("passthrough:///probe", grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			check := func(nonce, want string) {
				t.Helper()
				checkTrailer(t, cc, service, node.BootID(), nonce, want)
			}
			check("current", "closed")
			g.refresh(true, time.Now())
			check("current", node.BootID())
			check("expired", "")
			g.refresh(false, time.Now())
			check("current", "closed")
			g.refresh(true, time.Now())
			require.True(t, g.enter())
			require.Equal(t, "draining", g.BeginDrain().State)
			check("current", "closed")
			require.Equal(t, 1, g.Status().Inflight)
			g.leave()
			require.Equal(t, "drained", g.Status().State)
			check("current", "closed")
		})
	}
}

func checkTrailer(t *testing.T, cc *grpc.ClientConn, service, boot, nonce, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "1", xcontext.CtxColor, "blue",
		"pantheon-probe", "dev/"+service+"/blue/gate-a/42")
	var stream grpc.ClientStream
	var req, resp, vote proto.Message
	var err error
	data := []byte(boot + "/" + nonce)
	if service == "roma.room.service" {
		stream, err = room.NewTunnelServiceClient(cc).Tunnel(ctx)
		req, resp, vote = &room.TunnelRequest{Data: []byte(nonce)}, &room.TunnelResponse{}, &room.TunnelResponse{Data: data}
	} else {
		stream, err = player.NewTunnelServiceClient(cc).Tunnel(ctx)
		req, resp, vote = &player.TunnelRequest{Data: []byte(nonce)}, &player.TunnelResponse{}, &player.TunnelResponse{Data: data}
	}
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(req))
	require.NoError(t, stream.CloseSend())
	err = stream.RecvMsg(resp)
	if want == "" {
		require.Equal(t, codes.Aborted, status.Code(err))
		require.Empty(t, stream.Trailer().Get("pantheon-admission"))
		return
	}
	require.NoError(t, err)
	require.True(t, proto.Equal(vote, resp))
	require.ErrorIs(t, stream.RecvMsg(resp), io.EOF)
	require.Equal(t, []string{want}, stream.Trailer().Get("pantheon-admission"))
}
