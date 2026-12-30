package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"
)

type deadlineCaptureHook struct {
	mu       sync.Mutex
	deadline time.Time
	has      bool
}

func (h *deadlineCaptureHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected redis dial")
	}
}

func (h *deadlineCaptureHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		h.deadline, h.has = ctx.Deadline()
		h.mu.Unlock()
		if strCmd, ok := cmd.(*redis.StringCmd); ok {
			strCmd.SetVal("gate-endpoint-1")
		}
		return nil
	}
}

func (h *deadlineCaptureHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if intCmd, ok := cmd.(*redis.IntCmd); ok {
				intCmd.SetVal(1)
			}
		}
		return nil
	}
}

func (h *deadlineCaptureHook) lastDeadline() (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deadline, h.has
}

func startTimeoutTestGRPC(t *testing.T, grpcTimeout *durationpb.Duration, src data.GateSnapshotSource) (v1.PushServiceClient, *deadlineCaptureHook) {
	t.Helper()

	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	hook := &deadlineCaptureHook{}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	scope := core.SingleServerScope()
	rt, stopRT, err := core.NewRouteTableManagerWithScope(rdb, scope)
	require.NoError(t, err)
	t.Cleanup(stopRT)
	ps := data.NewPubSubManager(rdb, discard)

	var disp *data.GateDispatcher
	if src != nil {
		var closeDisp func()
		disp, closeDisp, err = data.NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
		require.NoError(t, err)
		t.Cleanup(closeDisp)
	}

	dom := domain.NewPubDomain(ps, rt, disp, discard)
	uc := biz.NewBroadcasterUsecase(dom, discard)
	svc := service.NewBroadcasterService(uc, discard)

	node := new(drainNode)
	gate := admission.New(node)
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	require.True(t, gate.Ready())

	callers, err := ParseCallers("127.0.0.1")
	require.NoError(t, err)

	gs := NewGRPCServerWithScope(&conf.Server{
		Grpc: &conf.Server_GRPC{Timeout: grpcTimeout},
	}, discard, svc, gate, callers, scope)

	rawLis := bufconn.Listen(1 << 20)
	lis := &fixedAddrListener{
		Listener: rawLis,
		remote:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321},
	}
	done := make(chan error, 1)
	go func() { done <- gs.Serve(lis) }()
	t.Cleanup(func() {
		require.NoError(t, gs.Stop(context.Background()))
		require.NoError(t, <-done)
	})

	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return rawLis.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	return v1.NewPushServiceClient(cc), hook
}

func TestGRPCServerTimeoutDefaultsAndDiscoverySnapshotBudget(t *testing.T) {
	t.Parallel()

	t.Run("nil config timeout defaults to 5s and inherits shorter caller deadline", func(t *testing.T) {
		t.Parallel()
		rpc, hook := startTimeoutTestGRPC(t, nil, nil)

		longCtx, cancelLong := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelLong()
		before := time.Now()
		_, err := rpc.Push(longCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
		require.NoError(t, err)
		dl, ok := hook.lastDeadline()
		require.True(t, ok)
		budget := dl.Sub(before)
		require.Greater(t, budget, 4*time.Second)
		require.LessOrEqual(t, budget, 5*time.Second+500*time.Millisecond)

		shortCtx, cancelShort := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancelShort()
		beforeShort := time.Now()
		_, err = rpc.Push(shortCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
		require.NoError(t, err)
		dlShort, ok := hook.lastDeadline()
		require.True(t, ok)
		shortBudget := dlShort.Sub(beforeShort)
		require.Greater(t, shortBudget, 50*time.Millisecond)
		require.LessOrEqual(t, shortBudget, 350*time.Millisecond)
	})

	t.Run("explicit config timeout is preserved", func(t *testing.T) {
		t.Parallel()
		rpc, hook := startTimeoutTestGRPC(t, durationpb.New(300*time.Millisecond), nil)

		longCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		before := time.Now()
		_, err := rpc.Push(longCtx, &v1.PushRequest{Uid: 17, Color: "blue"})
		require.NoError(t, err)
		dl, ok := hook.lastDeadline()
		require.True(t, ok)
		budget := dl.Sub(before)
		require.Greater(t, budget, 100*time.Millisecond)
		require.LessOrEqual(t, budget, 400*time.Millisecond)
	})

	t.Run("default discovery snapshot timeout is 1s", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			snapDL   time.Time
			hasSnap  bool
			beforeOp time.Time
		)
		src := &discoveryStubSource{
			fn: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				mu.Lock()
				snapDL, hasSnap = ctx.Deadline()
				mu.Unlock()
				return nil, errors.New("probe")
			},
		}
		rpc, _ := startTimeoutTestGRPC(t, nil, src)

		longCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		beforeOp = time.Now()
		_, err := rpc.Broadcast(longCtx, &v1.BroadcastRequest{
			Color: "blue",
			Sid:   1,
			Bodies: []*v1.PushBody{{
				Mod:  downlink.AnnouncementMod,
				Seq:  downlink.AnnouncementSeq,
				Data: []byte("budget-check"),
			}},
		})
		require.Error(t, err)
		mu.Lock()
		dl, ok := snapDL, hasSnap
		mu.Unlock()
		require.True(t, ok)
		budget := dl.Sub(beforeOp)
		require.Greater(t, budget, 600*time.Millisecond)
		require.LessOrEqual(t, budget, 1*time.Second+300*time.Millisecond)
	})
}
