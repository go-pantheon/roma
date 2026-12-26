package service

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestRoomPreDrain(t *testing.T) {
	t.Parallel()
	node := frameNode{}
	g := admission.New(node)
	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.ChainStreamInterceptor(ownership.ProbeContext(node), g.Stream))
	intra.RegisterTunnelServiceServer(srv, testTunnel(t, nil))
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	defer srv.Stop()
	cc, err := grpc.NewClient("passthrough:///rooms", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	openStream := func(md metadata.MD) intra.TunnelService_TunnelClient {
		t.Helper()
		s, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(ctx, md))
		require.NoError(t, err)
		return s
	}
	md := gateMetadata("72")
	_, err = openStream(md).Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	g.Refresh(t.Context(), func(context.Context) error { return nil })
	stream := openStream(md)
	require.NoError(t, stream.Send(hello(72)))
	ack, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "draining", g.BeginDrain().State)
	req := detailFragments(t, 72)[0]
	signFrame(t, req, ack.Envelope)
	require.NoError(t, stream.Send(req))
	_, err = stream.Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, "drained", g.Status().State)
	_, err = openStream(md).Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	md.Set("pantheon-probe", "bad")
	_, err = openStream(md).Recv()
	// The probe handler still runs, but rejects the invalid observer.
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
