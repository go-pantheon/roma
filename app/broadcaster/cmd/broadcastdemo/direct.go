package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/redis/go-redis/v9"
)

func direct(ctx context.Context, out io.Writer) error {
	const global = "gate.broadcast.message"
	p := &proxy{
		batch: 1, values: make(map[string]string), reject: "C", emptyTopic: "Z",
		inbox: map[string]chan string{
			"A": make(chan string, 4), "B": make(chan string, 4), global: make(chan string, 4),
		},
	}
	req := &push.PushRequest{Uid: 17, Color: "blue", Bodies: announcement().Bodies}
	const unknown = "publish outcome unknown"
	err := p.exchange(ctx, func(client redis.UniversalClient) (err error) {
		svc, routes := newService(client)
		defer func() { err = errors.Join(err, routes.Stop(ctx)) }()
		for _, step := range []struct{ endpoint, wantErr string }{
			{"", "no push route"}, {"A", ""}, {"B", ""}, {"C", "demo refused"}, {"Z", ""}, {"B", unknown}, {global, unknown},
		} {
			p.mu.Lock()
			p.values[routeKey(req.Uid)] = step.endpoint
			if step.wantErr == unknown {
				p.drop = "publish"
			}
			p.mu.Unlock()
			var callErr error
			if step.endpoint == global {
				_, callErr = svc.Broadcast(ctx, &push.BroadcastRequest{Color: req.Color, Sid: 1, Bodies: req.Bodies})
			} else {
				_, callErr = svc.Push(ctx, req)
			}
			if step.wantErr == "" {
				if callErr != nil {
					return callErr
				}
				continue
			}
			if callErr == nil {
				return fmt.Errorf("端点 %q 应返回 %q，实际返回成功", step.endpoint, step.wantErr)
			}
			failure := kerrors.FromError(callErr)
			if failure.Reason != "DB_FAILED" || !strings.Contains(failure.Message, step.wantErr) ||
				strings.Contains(failure.Message, unknown) != (step.wantErr == unknown) {
				return fmt.Errorf("端点 %q 应返回 %q，实际返回 %w", step.endpoint, step.wantErr, callErr)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = p.verifyDirect(global); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "空地址未发布，单推从 A 切到 B，C 拒绝，零订阅只算发布确认。\n丢失回复时，单推和全服广播各只发布一次，结果未知。")
	return err
}

func (p *proxy) verifyDirect(global string) error {
	topics := []string{"A", "B", "C", "Z", "B", global}
	replies := []string{accepted, accepted, refused, zeroSubscribers, "", ""}
	gets, pubs := 0, 0
	for _, cmd := range p.commands {
		if strings.EqualFold(cmd.args[0], "get") && len(cmd.args) == 2 && cmd.args[1] == routeKey(17) {
			gets++
			continue
		}
		if !strings.EqualFold(cmd.args[0], "publish") || len(cmd.args) != 3 || pubs >= len(topics) || cmd.args[1] != topics[pubs] || cmd.reply != replies[pubs] {
			return fmt.Errorf("第 %d 条发布目标或回执不符", pubs+1)
		}
		pubs++
	}
	if gets != 6 || pubs != len(topics) {
		return fmt.Errorf("实际查询 %d 次，发布 %d 次", gets, pubs)
	}
	return nil
}
