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
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
)

// 路由缓存正常停机也会由 xsync.Go 记录一条错误。仅过滤这条预期日志。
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

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("用法：roma-broadcast")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := fmt.Fprintln(out, "公开消息演示使用本地 RESP 代理和模拟消费者。代理接收或消费者读取均不代表玩家已读。"); err != nil {
		return err
	}
	if err := multicast(ctx, partial); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "场景一：5 名模拟玩家，21 无路由，跳过。向 3 个端点各提交一次。\n慢端暂停读取时，正常端已读取 17、18 的合并消息。慢端恢复后读取 19 的消息，20 所在端点明确拒绝。整次调用失败，未重发。"); err != nil {
		return err
	}
	if err := multicast(ctx, lostReply); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "场景二：代理收到 3 条发布，只回复 1 条便断开连接。另 2 条的结果对发送方未知。整次调用失败，未重发。\n本地消费者实际读取了 3 条消息。\nBROADCAST OK")
	return err
}

type scenario int

const (
	healthy scenario = iota
	partial
	lostReply
)

func routeKey(id int64) string {
	return routetable.Key("janus.gate.interface", "blue", id)
}

func announcement() *push.MulticastRequest {
	return &push.MulticastRequest{
		Color: "blue", Uids: []int64{17, 19, 21, 18, 20},
		Bodies: []*push.PushBody{{Mod: 1, Seq: 1, DataVersion: 1, Data: []byte("公开公告：活动开始")}},
	}
}

func multicast(ctx context.Context, mode scenario) error {
	p := &proxy{
		values: map[string]string{routeKey(17): "A", routeKey(18): "A", routeKey(19): "B", routeKey(20): "C"},
		inbox:  make(map[string]chan string), batch: 3,
	}
	switch mode {
	case partial:
		p.reject = "C"
	case lostReply:
		p.drop = "publish"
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

	var resp *push.MulticastResponse
	var rpcErr error
	err := p.exchange(ctx, func(client redis.UniversalClient) error {
		log := slog.Default()
		routes, _ := core.NewRouteTableManager(client)
		pub := domain.NewPubDomain(data.NewPubSubManager(client, log), routes, log)
		svc := service.NewBroadcasterService(biz.NewBroadcasterUsecase(pub, log), log)
		resp, rpcErr = svc.Multicast(ctx, announcement())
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
	if pending != 1 {
		return fmt.Errorf("正常端读取时，慢端积压 %d 条，预期 1 条", pending)
	}
	if mode == healthy {
		if rpcErr != nil {
			return rpcErr
		}
		if resp == nil {
			return errors.New("正常批次未返回响应")
		}
		return nil
	}
	if resp != nil || rpcErr == nil {
		return errors.New("未观察到整次调用失败")
	}
	if !errors.Is(rpcErr, xerrors.ErrAPIDBFailed) {
		return fmt.Errorf("失败类型不符：%w", rpcErr)
	}
	if mode == partial && !strings.Contains(rpcErr.Error(), "demo refused") {
		return fmt.Errorf("缺少明确拒绝错误：%w", rpcErr)
	}
	if mode == lostReply && !strings.Contains(rpcErr.Error(), "EOF") {
		return fmt.Errorf("未观察到应答中断：%w", rpcErr)
	}
	return ctx.Err()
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
		reply := accepted
		if mode == lostReply && i > 0 {
			reply = ""
		}
		if mode == partial && topic == "C" {
			reply = refused
			if len(read[topic]) != 0 {
				return errors.New("拒绝应答或消费记录不符")
			}
		} else if !slices.Equal(read[topic], []string{payload}) {
			return fmt.Errorf("端点 %s 未恰好读取一次原消息", topic)
		}
		if cmd.reply != reply {
			return fmt.Errorf("端点 %s 的代理应答异常 %q", topic, cmd.reply)
		}
	}
	return nil
}
