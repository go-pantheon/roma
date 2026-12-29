package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/client/broadcaster"
	result "github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func TestReportOverGRPC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		reject, drop bool
		want         result.Report
	}{
		{"healthy", false, false, result.Report{Missing: 1, Confirmed: 2}},
		{"partial", true, false, result.Report{Missing: 1, Confirmed: 1, Rejected: 1}},
		{"zero_before_eof", false, true, result.Report{Missing: 1, Confirmed: 1, Unknown: 1}},
		{"none", false, false, result.Report{Missing: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := proxy{values: map[string]string{routeKey(17): "A", routeKey(18): "B"}, inbox: map[string]chan string{"A": make(chan string, 1), "B": make(chan string, 1)}, batch: 2}
			if tc.reject {
				p.reject = "B"
			}
			if tc.drop {
				p.drop = "publish"
				p.zeroFirst = true
			}
			if tc.want.Missing == 3 {
				clear(p.values)
			}
			var got result.Report
			var rpcErr error
			err := p.exchange(ctx, func(db redis.UniversalClient) error {
				svc, routes := newService(db)
				lis := bufconn.Listen(1 << 20)
				server := grpc.NewServer()
				push.RegisterPushServiceServer(server, svc)
				done := make(chan error, 1)
				go func() { done <- server.Serve(lis) }()
				cc, err := grpc.NewClient("passthrough:///broadcaster", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
				if err == nil {
					req := announcement()
					req.Uids = []int64{17, 18, 21}
					publisher := broadcaster.NewPublisher(&broadcaster.Conn{Conn: &conn.Conn{ClientConnInterface: cc}})
					colored := xcontext.AppendToServerContext(ctx, xcontext.CtxColor, req.Color)
					got, rpcErr = publisher.MulticastWithReport(colored, req.Uids, req.Bodies)
					err = cc.Close()
				}
				server.Stop()
				return errors.Join(err, <-done, routes.Stop(ctx))
			})
			require.NoError(t, err)
			require.NotErrorIs(t, rpcErr, result.ErrUnavailable)
			require.Equal(t, tc.name == "healthy", rpcErr == nil)
			require.Equal(t, tc.want, got)
			require.Len(t, p.commands, 1+got.Confirmed+got.Rejected+got.Unknown)
		})
	}
}

type emptyRoute struct {
	redis.UniversalClient
	key       string
	published bool
}

func (r *emptyRoute) Get(_ context.Context, key string) *redis.StringCmd {
	r.key = key
	return redis.NewStringResult("", nil)
}

func (r *emptyRoute) Publish(context.Context, string, any) *redis.IntCmd {
	r.published = true
	return redis.NewIntResult(0, nil)
}

func TestPushRejectsEmptyRoute(t *testing.T) {
	t.Parallel()
	db := &emptyRoute{}
	svc, routes := newService(db)
	resp, err := svc.Push(t.Context(), &push.PushRequest{Uid: 17, Color: "blue", Bodies: announcement().Bodies})
	require.NoError(t, routes.Stop(t.Context()))
	require.Error(t, err)
	require.Nil(t, resp)
	require.Equal(t, routeKey(17), db.key)
	require.False(t, db.published)
}
