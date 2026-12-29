package downlink

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

const DefaultGateTimeout = 3 * time.Second

func directTCP4Dialer(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp4", addr)
}

// DialGate creates a direct IPv4 gRPC client to a trusted Janus gate endpoint
// with retries and HTTP proxies disabled.
func DialGate(addr string, extraOpts ...grpc.DialOption) (*grpc.ClientConn, error) {
	gates, err := ParseGates(addr)
	if err != nil || len(gates) != 1 {
		return nil, fmt.Errorf("invalid gate endpoint %q", addr)
	}
	opts := make([]grpc.DialOption, 0, 5+len(extraOpts))
	opts = append(opts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
		grpc.WithNoProxy(),
		grpc.WithContextDialer(directTCP4Dialer),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(false)),
	)
	opts = append(opts, extraOpts...)
	return grpc.NewClient("passthrough:///"+gates[0], opts...)
}

// PushGate performs a single bounded RPC to Janus PushService.Push using the
// generated gate push client and types, carrying only x-pantheon-color and
// x-pantheon-sid outgoing headers with no retry, and returns the classified status.
func PushGate(ctx context.Context, cc grpc.ClientConnInterface, color string, sid int64, body *v1.PushBody) Status {
	if cc == nil || body == nil {
		return StatusUnknown
	}
	md := metadata.Pairs(
		HeaderColor, color,
		HeaderSID, strconv.FormatInt(sid, 10),
	)
	callCtx := metadata.NewOutgoingContext(ctx, md)
	req := &gatev1.PushRequest{
		Body: &gatev1.PushBody{
			Data:        body.GetData(),
			DataVersion: body.GetDataVersion(),
			Obj:         body.GetObj(),
			Mod:         body.GetMod(),
			Seq:         body.GetSeq(),
		},
	}
	var trailer metadata.MD
	resp, err := gatev1.NewPushServiceClient(cc).Push(
		callCtx,
		req,
		grpc.Trailer(&trailer),
		grpc.WaitForReady(false),
	)
	if err != nil {
		return ClassifyGateResult(false, trailer, err)
	}
	return ClassifyGateResult(resp.GetPushed(), trailer, nil)
}
