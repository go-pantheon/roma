package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	broadcasterclient "github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/downlink"
	"google.golang.org/grpc"
)

const (
	downlinkServiceName = "roma.broadcaster.service"
	downlinkColor       = "blue"
	downlinkSID         = "1"
)

type staticDiscovery struct {
	instance *registry.ServiceInstance
}

func (d staticDiscovery) GetService(_ context.Context, name string) ([]*registry.ServiceInstance, error) {
	if name != downlinkServiceName {
		return nil, fmt.Errorf("unexpected discovery target %q", name)
	}
	return []*registry.ServiceInstance{d.instance}, nil
}

func (d staticDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	return &staticWatcher{ctx: ctx, initial: instances}, nil
}

type staticWatcher struct {
	ctx     context.Context
	initial []*registry.ServiceInstance
}

func (w *staticWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.initial != nil {
		instances := w.initial
		w.initial = nil
		return instances, nil
	}
	<-w.ctx.Done()
	return nil, w.ctx.Err()
}

func (*staticWatcher) Stop() error { return nil }

func parseLoopbackDownlinkGates(raw string) ([]string, error) {
	gates, err := downlink.ParseGates(raw)
	if err != nil {
		return nil, err
	}
	if len(gates) != 2 {
		return nil, fmt.Errorf("预期 2 个本地网关地址，实际 %d 个", len(gates))
	}
	loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	for _, g := range gates {
		ap, parseErr := netip.ParseAddrPort(g)
		if parseErr != nil || ap.Addr() != loopback {
			return nil, fmt.Errorf("演示模式仅允许 127.0.0.1 本地环回网关地址：%q", g)
		}
	}
	return gates, nil
}

type downlinkMode int

const (
	downlinkHealthy downlinkMode = iota
	downlinkPartial
	downlinkSlow
)

type downlinkSpec struct {
	text      string
	want      []downlink.Status
	marker    string
	expectErr bool
}

func specForDownlinkMode(mode downlinkMode) (downlinkSpec, error) {
	switch mode {
	case downlinkHealthy:
		return downlinkSpec{
			text:   "公告一",
			want:   []downlink.Status{downlink.StatusQueued, downlink.StatusQueued},
			marker: "DOWNLINK_SENT",
		}, nil
	case downlinkPartial:
		return downlinkSpec{
			text:      "公告二",
			want:      []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown},
			marker:    "DOWNLINK_PARTIAL",
			expectErr: true,
		}, nil
	case downlinkSlow:
		return downlinkSpec{
			text:      "公告三",
			want:      []downlink.Status{downlink.StatusQueued, downlink.StatusPartial},
			marker:    "DOWNLINK_SLOW_PARTIAL",
			expectErr: true,
		}, nil
	default:
		return downlinkSpec{}, fmt.Errorf("未知直连广播模式：%d", mode)
	}
}

func verifyDownlinkResult(spec downlinkSpec, report downlink.Report, rpcErr error) error {
	if spec.expectErr {
		if rpcErr == nil {
			return fmt.Errorf("部分失败模式预期返回错误，实际成功，结果 %v", report.Results)
		}
		if errors.Is(rpcErr, downlink.ErrUnavailable) {
			return fmt.Errorf("部分失败模式未获取有效每网关回执：%w", rpcErr)
		}
	} else if rpcErr != nil {
		return fmt.Errorf("直连全服广播失败（结果 %v）：%w", report.Results, rpcErr)
	}
	if !slices.Equal(report.Results, spec.want) {
		return fmt.Errorf("每网关回执不符：实际 %v，预期 %v", report.Results, spec.want)
	}
	return nil
}

func runDownlink(ctx context.Context, rawGates string, mode downlinkMode, out io.Writer) (err error) {
	spec, err := specForDownlinkMode(mode)
	if err != nil {
		return err
	}
	gates, err := parseLoopbackDownlinkGates(rawGates)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	dispatcher, closeDispatcher, err := data.NewGateDispatcher(gates)
	if err != nil {
		return err
	}
	defer closeDispatcher()

	discard := slog.New(slog.DiscardHandler)
	pub := domain.NewPubDomain(nil, nil, dispatcher, discard)
	svc := service.NewBroadcasterService(biz.NewBroadcasterUsecase(pub, discard), discard)

	callers, err := server.ParseCallers("127.0.0.1")
	if err != nil {
		return err
	}
	node := new(demoNode)
	gate := admission.New(node)
	gate.Refresh(ctx, func(context.Context) error { return nil })
	if !gate.Ready() {
		return errors.New("广播服务未就绪")
	}

	cfg := &conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	gs := server.NewGRPCServer(cfg, discard, svc, gate, callers)
	rpcAddr, err := gs.Endpoint()
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- gs.Start(ctx) }()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		err = errors.Join(err, gs.Stop(stopCtx), <-done)
	}()

	d := staticDiscovery{instance: &registry.ServiceInstance{
		Name:      downlinkServiceName,
		Metadata:  map[string]string{profile.ColorKey: downlinkColor},
		Endpoints: []string{"grpc://" + rpcAddr.Host},
	}}
	conn, err := broadcasterclient.NewConn(discard, nil, d)
	if err != nil {
		return err
	}
	defer func() {
		if cc, ok := conn.ClientConnInterface.(*grpc.ClientConn); ok {
			err = errors.Join(err, cc.Close())
		}
	}()

	pubClient := broadcasterclient.NewPublisher(conn)
	callCtx := xcontext.AppendToServerContext(ctx, xcontext.CtxColor, downlinkColor, xcontext.CtxSID, downlinkSID)

	bodies := []*push.PushBody{{
		Mod:         downlink.AnnouncementMod,
		Seq:         downlink.AnnouncementSeq,
		Obj:         0,
		DataVersion: 0,
		Data:        []byte(spec.text),
	}}
	report, rpcErr := pubClient.BroadcastWithReport(callCtx, bodies)
	if err := verifyDownlinkResult(spec, report, rpcErr); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, spec.marker)
	return err
}
