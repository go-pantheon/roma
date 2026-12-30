package broadcaster

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/selector"
	"github.com/go-kratos/kratos/v3/transport"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/router/routetable/redis"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/broadcastlog"
	"github.com/go-pantheon/roma/pkg/startup"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	grpcmd "google.golang.org/grpc/metadata"
)

const (
	serviceName          = "roma.broadcaster.service"
	gateServiceName      = "janus.gate.interface"
	MetadataSIDKey       = "pantheon.sid"
	BroadcasterSIDHeader = "pantheon-broadcaster-sid"

	DefaultRPCTimeout       = 2 * time.Second
	DefaultBroadcastTimeout = 6 * time.Second
)

func defaultMethodTimeout(operation string) time.Duration {
	if operation == v1.PushService_Broadcast_FullMethodName {
		return DefaultBroadcastTimeout
	}
	return DefaultRPCTimeout
}

func methodTimeoutMiddleware() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			var operation string
			if tr, ok := transport.FromClientContext(ctx); ok && tr != nil {
				operation = tr.Operation()
			}
			callCtx, cancel := context.WithTimeout(ctx, defaultMethodTimeout(operation))
			defer cancel()
			return handler(callCtx, req)
		}
	}
}

type Conn struct {
	*conn.Conn
	multiSID bool
}

// GateRouteServiceName returns the Redis route-table service namespace for the
// Janus gate directory. Single-server mode (including explicit non-1 SID) keeps
// "janus.gate.interface"; explicit multi-SID mode namespaces every SID under
// "janus.gate.interface.sid.<N>".
func GateRouteServiceName(sid startup.ServerID, multiSID bool) (string, error) {
	if !sid.Valid() {
		return "", startup.ErrInvalidServerID
	}
	if !multiSID {
		return gateServiceName, nil
	}
	return gateServiceName + ".sid." + sid.String(), nil
}

func newNodeFilter(multiSID bool) selector.NodeFilter {
	return func(ctx context.Context, nodes []selector.Node) []selector.Node {
		md, ok := grpcmd.FromOutgoingContext(ctx)
		if !ok {
			return nil
		}
		colors := md.Get(xcontext.CtxColor)
		if len(colors) != 1 || colors[0] == "" || strings.TrimSpace(colors[0]) != colors[0] {
			return nil
		}
		wantColor := colors[0]

		var wantSID string
		if multiSID {
			sids := md.Get(BroadcasterSIDHeader)
			if len(sids) != 1 {
				return nil
			}
			if _, err := startup.ParseCanonicalPositiveSID(sids[0]); err != nil {
				return nil
			}
			wantSID = sids[0]
		} else if len(md.Get(BroadcasterSIDHeader)) > 0 {
			return nil
		}

		matched := make([]selector.Node, 0, len(nodes))
		for _, n := range nodes {
			nodeMD := n.Metadata()
			if nodeMD[profile.ColorKey] != wantColor {
				continue
			}
			nodeSID, hasSID := nodeMD[MetadataSIDKey]
			if multiSID {
				if !hasSID || nodeSID != wantSID {
					continue
				}
			} else if hasSID {
				continue
			}
			matched = append(matched, n)
		}
		return matched
	}
}

func NewConn(logger *slog.Logger, rt *GateRouteTable, r registry.Discovery) (*Conn, error) {
	return NewConnWithMode(logger, rt, r, false)
}

func NewConnFromEnv(logger *slog.Logger, rt *GateRouteTable, r registry.Discovery) (*Conn, error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	return NewConnWithMode(logger, rt, r, multiSID)
}

func NewConnWithMode(logger *slog.Logger, _ *GateRouteTable, r registry.Discovery, multiSID bool) (*Conn, error) {
	cc, err := kgrpc.NewClient(context.Background(),
		kgrpc.WithEndpoint("discovery:///"+serviceName),
		kgrpc.WithDiscovery(r),
		kgrpc.WithSubset(0),
		kgrpc.WithNodeFilter(newNodeFilter(multiSID)),
		kgrpc.WithTimeout(DefaultBroadcastTimeout),
		kgrpc.WithOptions(grpc.WithDisableRetry()),
		kgrpc.WithMiddleware(
			methodTimeoutMiddleware(),
			broadcastlog.Recovery(logger, "client", "grpc"),
			metadata.Client(),
			tracing.Client(),
			metrics.Client(),
			broadcastlog.Request(logger, "client", "grpc"),
		),
	)
	if err != nil {
		return nil, err
	}

	return &Conn{
		Conn:     &conn.Conn{ClientConnInterface: cc},
		multiSID: multiSID,
	}, nil
}

type GateRouteTable struct {
	routetable.ReadOnlyRouteTable
}

func NewGateRouteTable(db goredis.UniversalClient) *GateRouteTable {
	return &GateRouteTable{
		ReadOnlyRouteTable: routetable.NewReadOnlyRouteTable(redis.New(db), gateServiceName),
	}
}

func NewGateRouteTableForServer(db goredis.UniversalClient, sid startup.ServerID, multiSID bool) (*GateRouteTable, error) {
	name, err := GateRouteServiceName(sid, multiSID)
	if err != nil {
		return nil, err
	}
	return &GateRouteTable{
		ReadOnlyRouteTable: routetable.NewReadOnlyRouteTable(redis.New(db), name),
	}, nil
}

func NewGateRouteTableFromEnv(db goredis.UniversalClient) (*GateRouteTable, error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	sid, err := startup.ServerIDFromEnv()
	if err != nil {
		return nil, err
	}
	return NewGateRouteTableForServer(db, sid, multiSID)
}
