package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// Only the external registration lease is simulated. The admission gate
// and both transports are the same ones used by the standalone service.
type demoNode struct{ retired atomic.Bool }

func (*demoNode) BootID() string { return "local-broadcast" }
func (n *demoNode) Valid() bool  { return !n.retired.Load() }
func (n *demoNode) Retire()      { n.retired.Store(true) }
func (n *demoNode) Alive(_ context.Context, id string) (bool, error) {
	return id == n.BootID() && n.Valid(), nil
}

type endpoints struct {
	web      string
	rpc      push.PushServiceClient
	gate     *admission.Gate
	node     *demoNode
	httpLogs *logCapture
	grpcLogs *logCapture
}

func announcementRequest() *push.BroadcastRequest {
	return &push.BroadcastRequest{Color: "blue", Sid: 1, Bodies: announcement().Bodies}
}

func (e endpoints) post(ctx context.Context, want int) error {
	raw, err := protojson.Marshal(announcementRequest())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.web+"/broadcast", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "192.0.2.9")
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	if err = resp.Body.Close(); err != nil {
		return err
	}
	if resp.StatusCode != want {
		return fmt.Errorf("HTTP 广播返回 %d，预期 %d", resp.StatusCode, want)
	}
	return nil
}

func (e endpoints) call(ctx context.Context, want codes.Code) error {
	ctx = metadata.AppendToOutgoingContext(ctx, "x-forwarded-for", "192.0.2.9")
	_, err := e.rpc.Broadcast(ctx, announcementRequest())
	if status.Code(err) != want {
		return fmt.Errorf("gRPC 广播返回 %s，预期 %s", status.Code(err), want)
	}
	return nil
}

func (e endpoints) reject(ctx context.Context) error {
	return errors.Join(e.post(ctx, http.StatusServiceUnavailable), e.call(ctx, codes.Unavailable))
}

func withPublishers(ctx context.Context, client redis.UniversalClient, allowed string, run func(endpoints) error) (err error) {
	callers, err := server.ParseCallers(allowed)
	if err != nil {
		return err
	}
	node := new(demoNode)
	gate := admission.New(node)
	svc, routes := newService(client)
	defer func() { err = errors.Join(err, routes.Stop(ctx)) }()
	const addr = "127.0.0.1:0"
	cfg := &conf.Server{Http: &conf.Server_HTTP{Addr: addr}, Grpc: &conf.Server_GRPC{Addr: addr}}
	httpLogs := newLogCapture()
	grpcLogs := newLogCapture()
	web := server.NewHTTPServer(cfg, httpLogs.logger(), svc, gate, callers)
	rpc := server.NewGRPCServer(cfg, grpcLogs.logger(), svc, gate, callers)
	webAddr, err := web.Endpoint()
	if err != nil {
		return err
	}
	done := make(chan error, 2)
	go func() { done <- web.Start(ctx) }()
	defer func() { err = errors.Join(err, web.Stop(ctx), <-done) }()
	rpcAddr, err := rpc.Endpoint()
	if err != nil {
		return err
	}
	go func() { done <- rpc.Start(ctx) }()
	defer func() { err = errors.Join(err, rpc.Stop(ctx), <-done) }()
	cc, err := grpc.NewClient("passthrough:///"+rpcAddr.Host, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDisableRetry())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cc.Close()) }()
	gate.Refresh(ctx, server.NewDependencies(client))
	if !gate.Ready() {
		return errors.New("广播服务未就绪")
	}
	return run(endpoints{webAddr.String(), push.NewPushServiceClient(cc), gate, node, httpLogs, grpcLogs})
}

var boundaryForbiddenMarkers = []string{"公开公告：活动开始", "192.0.2.9", "simulated Redis outage"}

func boundary(ctx context.Context, out io.Writer) error {
	const topic = "gate.broadcast.message"
	events := make(chan string, 4)
	replies := make(chan struct{}, 1)
	replies <- struct{}{}
	p := &proxy{batch: 1, inbox: map[string]chan string{topic: events}, replies: replies}
	err := p.exchange(ctx, func(client redis.UniversalClient) error {
		if err := withPublishers(ctx, client, "192.0.2.9", func(e endpoints) error {
			return errors.Join(
				e.post(ctx, http.StatusForbidden),
				e.call(ctx, codes.PermissionDenied),
				e.httpLogs.expect(nil, boundaryForbiddenMarkers),
				e.grpcLogs.expect(nil, boundaryForbiddenMarkers),
			)
		}); err != nil {
			return err
		}
		if err := withPublishers(ctx, client, "127.0.0.1", func(e endpoints) error {
			e.node.Retire()
			return errors.Join(
				e.reject(ctx),
				e.httpLogs.expect(nil, boundaryForbiddenMarkers),
				e.grpcLogs.expect(nil, boundaryForbiddenMarkers),
			)
		}); err != nil {
			return err
		}
		if len(events) != 0 {
			return errors.New("被拒调用触发发布")
		}
		return withPublishers(ctx, client, "127.0.0.1", func(e endpoints) error {
			return e.exerciseDrain(ctx, client, events, replies)
		})
	})
	if err != nil {
		return err
	}
	if len(p.commands) != 2 || len(events) != 0 {
		return errors.New("广播发生丢失或重复")
	}
	_, err = fmt.Fprintln(out, "HTTP 与 gRPC 均拒绝非白名单来源和失权请求。发布依赖恢复后可重新提交。排空期间拒绝新发布，在途广播确认 1 次。")
	return err
}

func (e endpoints) exerciseDrain(ctx context.Context, client redis.UniversalClient, events <-chan string, replies chan struct{}) error {
	release := sync.OnceFunc(func() { close(replies) })
	defer release()
	e.gate.Refresh(ctx, func(context.Context) error { return errors.New("simulated Redis outage") })
	if err := e.reject(ctx); err != nil {
		return err
	}
	if err := errors.Join(
		e.httpLogs.expect(nil, boundaryForbiddenMarkers),
		e.grpcLogs.expect(nil, boundaryForbiddenMarkers),
	); err != nil {
		return err
	}
	e.gate.Refresh(ctx, server.NewDependencies(client))
	if err := e.post(ctx, http.StatusOK); err != nil {
		return err
	}
	if len(events) != 1 {
		return errors.New("HTTP 发布次数异常")
	}
	<-events
	wantHTTP := []wantLog{{role: "server", transport: "http", operation: "Broadcast", result: "ok"}}
	if err := e.httpLogs.expect(wantHTTP, boundaryForbiddenMarkers); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- e.call(ctx, codes.OK) }()
	select {
	case <-events:
	case err := <-done:
		return errors.Join(errors.New("未观察到在途发布"), err)
	case <-ctx.Done():
		return ctx.Err()
	}
	state := e.gate.BeginDrain()
	if state.State != "draining" || state.Inflight != 1 {
		return errors.New("排空未跟踪在途发布")
	}
	denied := e.reject(ctx)
	release()
	if err := errors.Join(denied, server.WaitDrain(ctx, e.gate), <-done); err != nil {
		return err
	}
	if e.gate.Status().State != "drained" {
		return errors.New("广播服务未排空")
	}
	wantGRPC := []wantLog{{role: "server", transport: "grpc", operation: "Broadcast", result: "ok"}}
	return errors.Join(
		e.httpLogs.expect(wantHTTP, boundaryForbiddenMarkers),
		e.grpcLogs.expect(wantGRPC, boundaryForbiddenMarkers),
	)
}
