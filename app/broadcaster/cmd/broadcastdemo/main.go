package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	result "github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
)

// 仅过滤旧缓存明确的正常停机记录。其他错误仍须输出。
type demoLog struct{ slog.Handler }

func (l demoLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Level == slog.LevelError && r.Message == "goroutine error occurred." {
		var cache, stopped bool
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "message":
				cache = a.Value.String() == "route-table-cache-cleanup"
			case "error":
				stopped = a.Value.String() == xsync.ErrStopByTrigger.Error()
			}
			return true
		})
		if cache && stopped {
			return nil
		}
	}
	return l.Handler.Handle(ctx, r)
}

func main() {
	slog.SetDefault(slog.New(demoLog{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})}))
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "广播演示失败：", err)
		os.Exit(1)
	}
}

func usageError() error {
	return errors.New("用法：roma-broadcast [--downlink <ip1:port1,ip2:port2> | --downlink-partial <ip1:port1,ip2:port3> | --downlink-slow <ip1:port1,ip2:port2> | --downlink-discovery <ip1:port1> <ip2:port2> <ip3:port3>]")
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 2 {
		switch args[0] {
		case "--downlink":
			return runDownlink(ctx, args[1], downlinkHealthy, out)
		case "--downlink-partial":
			return runDownlink(ctx, args[1], downlinkPartial, out)
		case "--downlink-slow":
			return runDownlink(ctx, args[1], downlinkSlow, out)
		default:
			return usageError()
		}
	}
	if len(args) == 4 && args[0] == "--downlink-discovery" {
		return runDownlinkDiscovery(ctx, args[1:], out)
	}
	if len(args) != 0 {
		return usageError()
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := fmt.Fprintln(out, "公开消息演示使用本地 RESP 代理和模拟消费者。代理接收或消费者读取均不代表玩家已读。"); err != nil {
		return err
	}
	for _, phase := range []scenario{noRoute, partial, lostReply, zeroThenLost} {
		if err := multicast(ctx, phase, out); err != nil {
			return err
		}
	}
	if err := boundary(ctx, out); err != nil {
		return err
	}
	if err := direct(ctx, out); err != nil {
		return err
	}
	if err := checkBroadcastLogs(ctx, out); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "BROADCAST OK")
	return err
}

type scenario int

const (
	healthy scenario = iota
	partial
	lostReply
	noRoute
	zeroThenLost
)

func showReport(out io.Writer, mode scenario, r result.Report) error {
	var detail string
	switch mode {
	case noRoute:
		_, err := fmt.Fprintf(out, "无路由 %d 人，未发布。\n", r.Missing)
		return err
	case partial:
		detail = "慢端暂停时正常端收到 17 和 18 的合并消息。慢端恢复后读取 19 的消息，20 所在端点明确拒绝，服务端保留 Redis 拒绝原因。"
	case lostReply:
		detail = "代理只回复第一条就断开。三个模拟消费端均读到消息，未重发。"
	case zeroThenLost:
		detail = "首条回复订阅数为 0，随后断开。零订阅仍算发布确认，不能当成用户收到。"
	}
	_, err := fmt.Fprintf(out, "无路由 %d 人。按端点统计，确认 %d，拒绝 %d，未知 %d。%s\n", r.Missing, r.Confirmed, r.Rejected, r.Unknown, detail)
	return err
}

func routeKey(id int64) string {
	return routetable.Key("janus.gate.interface", "blue", id)
}

func announcement() *push.MulticastRequest {
	return &push.MulticastRequest{
		Color: "blue", Uids: []int64{17, 19, 21, 18, 20},
		Bodies: []*push.PushBody{{Mod: 1, Seq: 1, DataVersion: 1, Data: []byte("公开公告：活动开始")}},
	}
}

func newService(client redis.UniversalClient) (*service.BroadcasterService, *core.RouteTableManager) {
	log := slog.Default()
	routes, _ := core.NewRouteTableManager(client)
	pub := domain.NewPubDomain(data.NewPubSubManager(client, log), routes, nil, log)
	svc := service.NewBroadcasterService(biz.NewBroadcasterUsecase(pub, log), log)
	return svc, routes
}

func multicast(ctx context.Context, mode scenario, out io.Writer) error {
	p := &proxy{
		values: map[string]string{routeKey(17): "A", routeKey(18): "A", routeKey(19): "B", routeKey(20): "C"},
		inbox:  make(map[string]chan string), batch: 3,
	}
	switch mode {
	case partial:
		p.reject = "C"
	case lostReply, zeroThenLost:
		p.drop = "publish"
		p.zeroFirst = mode == zeroThenLost
	case noRoute:
		clear(p.values)
	}
	for _, topic := range []string{"A", "B", "C"} {
		p.inbox[topic] = make(chan string, 8)
	}
	ready, resume := make(chan struct{}), make(chan struct{})
	slow := make(chan []string, 1)
	go func() {
		close(ready)
		<-resume
		slow <- consume(p.inbox["B"])
	}()
	<-ready

	var report result.Report
	var rpcErr error
	err := p.exchange(ctx, func(client redis.UniversalClient) error {
		svc, routes := newService(client)
		report, rpcErr = svc.MulticastWithReport(ctx, announcement())
		return routes.Stop(ctx)
	})
	for _, queue := range p.inbox {
		close(queue)
	}
	fast := consume(p.inbox["A"])
	pending := len(p.inbox["B"])
	close(resume)
	read := map[string][]string{"A": fast, "B": <-slow, "C": consume(p.inbox["C"])}
	if err != nil {
		return err
	}
	if err := p.verify(mode, read); err != nil {
		return err
	}
	if mode != noRoute && mode != zeroThenLost && pending != 1 {
		return fmt.Errorf("正常端读取时，慢端积压 %d 条，预期 1 条", pending)
	}
	if err := checkReport(mode, report, rpcErr); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return showReport(out, mode, report)
}

func checkReport(mode scenario, report result.Report, rpcErr error) error {
	want := result.Report{Missing: 1, Confirmed: 3}
	switch mode {
	case partial:
		want.Confirmed, want.Rejected = 2, 1
	case lostReply, zeroThenLost:
		want.Confirmed, want.Unknown = 1, 2
	case noRoute:
		want = result.Report{Missing: 5}
	}
	if report != want {
		return fmt.Errorf("服务汇总 %v 与实际场景不符，预期 %v", report, want)
	}
	if mode == healthy {
		return rpcErr
	}
	if !errors.Is(rpcErr, xerrors.ErrAPIDBFailed) {
		return errors.Join(errors.New("未收到明确的失败状态"), rpcErr)
	}
	if errors.Unwrap(rpcErr) == nil {
		return errors.New("多播错误丢失原始原因")
	}
	if mode == partial {
		var rejected redis.Error
		if !errors.As(rpcErr, &rejected) {
			return errors.New("多播错误丢失 Redis 拒绝原因")
		}
	}
	return nil
}

func consume(queue <-chan string) []string {
	var read []string
	for payload := range queue {
		read = append(read, payload)
	}
	return read
}

func (p *proxy) verify(mode scenario, read map[string][]string) error {
	req := announcement()
	want := map[string][]int64{"A": {17, 18}, "B": {19}, "C": {20}}
	keys := make([]string, 0, len(req.Uids))
	for _, id := range req.Uids {
		keys = append(keys, routeKey(id))
	}
	if len(p.commands) == 0 || !strings.EqualFold(p.commands[0].args[0], "mget") || !slices.Equal(keys, p.commands[0].args[1:]) {
		return errors.New("未一次查询完整名单")
	}
	pubs := p.commands[1:]
	if mode == noRoute {
		if len(pubs) != 0 {
			return errors.New("无路由时仍然发布")
		}
		return nil
	}
	if len(pubs) != len(want) {
		return fmt.Errorf("跨 %d 个连接观测到 PUBLISH 总数 %d，预期 %d", p.connections, len(pubs), len(want))
	}
	for i, cmd := range pubs {
		if cmd.connection != pubs[0].connection || len(cmd.args) != 3 || !strings.EqualFold(cmd.args[0], "publish") {
			return errors.New("预期一条发布管线")
		}
		topic, payload := cmd.args[1], cmd.args[2]
		var msg push.PushMessage
		if err := proto.Unmarshal([]byte(payload), &msg); err != nil {
			return err
		}
		if want[topic] == nil || !proto.Equal(&msg, &push.PushMessage{Uids: want[topic], Bodies: req.Bodies}) {
			return fmt.Errorf("端点 %s 的收件人或消息体不符，实际名单 %v", topic, msg.Uids)
		}
		delete(want, topic)
		if err := verifyReply(mode, i, cmd, read[topic]); err != nil {
			return err
		}
	}
	return nil
}

func verifyReply(mode scenario, i int, cmd *command, read []string) error {
	topic, payload := cmd.args[1], cmd.args[2]
	reply := accepted
	want := []string{payload}
	switch {
	case mode == zeroThenLost && i == 0:
		reply, want = zeroSubscribers, nil
	case mode == partial && topic == "C":
		reply, want = refused, nil
	case (mode == lostReply || mode == zeroThenLost) && i > 0:
		reply = ""
	}
	if cmd.reply != reply || !slices.Equal(read, want) {
		return fmt.Errorf("端点 %s 的代理应答或消费记录不符", topic)
	}
	return nil
}
