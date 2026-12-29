package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	zeroSubscribers = ":0\r\n"
	accepted        = ":1\r\n"
	refused         = "-ERR demo refused\r\n"
)

type command struct {
	connection int
	args       []string
	reply      string // 仅记录已写回的应答
}

// 只模拟本次客户端使用的 RESP 子集。普通连接和管线连接可并行，断线不清空记录。
type proxy struct {
	values      map[string]string
	inbox       map[string]chan string
	zeroFirst   bool
	emptyTopic  string
	reject      string
	rejectReply string
	batch       int
	connections int
	mu          sync.Mutex
	drop        string
	commands    []*command
	replies     <-chan struct{}
}

func (p *proxy) exchange(ctx context.Context, call func(redis.UniversalClient) error) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- p.serve(ctx, ln) }()

	timeout := durationpb.New(time.Second)
	client, cleanup, err := data.NewRedisClient(&conf.Data{Redis: &conf.Data_Redis{
		Addr: ln.Addr().String(), DialTimeout: timeout, ReadTimeout: timeout, WriteTimeout: timeout,
	}})
	if err == nil {
		err = call(client)
	}
	if cleanup != nil {
		cleanup()
	}
	closeErr := ln.Close()
	return errors.Join(err, closeErr, <-done, ctx.Err())
}

func (p *proxy) serve(ctx context.Context, ln net.Listener) error {
	var handlers sync.WaitGroup
	failures := make(chan error, 1)
	for {
		conn, err := ln.Accept()
		if err != nil {
			handlers.Wait()
			close(failures)
			if errors.Is(err, net.ErrClosed) {
				return <-failures
			}
			return errors.Join(err, <-failures)
		}
		p.connections++
		id := p.connections
		handlers.Go(func() {
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			defer func() { _ = conn.Close() }()
			if err := p.handle(conn, id); err != nil {
				select {
				case failures <- err:
				default:
				}
			}
		})
	}
}

func (p *proxy) handle(conn net.Conn, id int) error {
	r := bufio.NewReader(conn)
	for {
		args, err := readCommand(r)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		op := strings.ToLower(args[0])
		switch op {
		case "hello":
			_, err = io.WriteString(conn, "-ERR unknown command 'hello'\r\n")
		case "client":
			if len(args) < 2 || !strings.EqualFold(args[1], "setinfo") {
				return errors.New("不支持的 CLIENT 命令")
			}
			_, err = io.WriteString(conn, "+OK\r\n")
		case "ping":
			_, err = io.WriteString(conn, "+PONG\r\n")
		case "get", "mget", "publish":
			p.mu.Lock()
			drop := op == p.drop
			if drop {
				p.drop = ""
			}
			p.mu.Unlock()
			err = p.respond(conn, r, id, args, drop)
			if drop {
				return err
			}
		default:
			return fmt.Errorf("不支持的 RESP 命令 %q", op)
		}
		if err != nil {
			return err
		}
	}
}

// 先收齐管线再应答。故障只注入一次，重连后的重发会被正常记录和处理。
func (p *proxy) respond(conn net.Conn, r *bufio.Reader, id int, args []string, drop bool) error {
	op := strings.ToLower(args[0])
	n := 1
	if op == "publish" || drop {
		p.mu.Lock()
		n = p.batch
		p.mu.Unlock()
	}
	batch := make([]command, n)
	replies := make([]string, n)
	for i := range n {
		if i > 0 {
			next, err := readCommand(r)
			if err != nil {
				return fmt.Errorf("管线未收齐：%w", err)
			}
			args = next
		}
		if !strings.EqualFold(args[0], op) {
			return errors.New("管线内命令类型不一致")
		}
		batch[i] = command{connection: id, args: args}
		p.mu.Lock()
		p.commands = append(p.commands, &batch[i])
		p.mu.Unlock()
		if p.zeroFirst && op == "publish" && drop && i == 0 {
			replies[i] = zeroSubscribers
			continue
		}
		reply, err := p.execute(op, args)
		if err != nil {
			return err
		}
		replies[i] = reply
	}
	if drop && n == 1 {
		return nil
	}
	for i, reply := range replies {
		if _, err := io.WriteString(conn, reply); err != nil {
			return err
		}
		p.mu.Lock()
		batch[i].reply = reply
		p.mu.Unlock()
		if drop {
			break
		}
	}
	return nil
}

func (p *proxy) setFault(batch int, drop string) {
	p.mu.Lock()
	p.batch = batch
	p.drop = drop
	p.mu.Unlock()
}

func (p *proxy) publishCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, cmd := range p.commands {
		if len(cmd.args) > 0 && strings.EqualFold(cmd.args[0], "publish") {
			count++
		}
	}
	return count
}

func (p *proxy) execute(op string, args []string) (string, error) {
	if op == "get" && len(args) == 2 {
		p.mu.Lock()
		value, ok := p.values[args[1]]
		p.mu.Unlock()
		if !ok {
			return "$-1\r\n", nil
		}
		return fmt.Sprintf("$%d\r\n%s\r\n", len(value), value), nil
	}
	if op == "mget" {
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(args)-1)
		for _, key := range args[1:] {
			if value, ok := p.values[key]; ok {
				fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(value), value)
			} else {
				b.WriteString("$-1\r\n")
			}
		}
		return b.String(), nil
	}
	if len(args) != 3 {
		return "", errors.New("PUBLISH 参数数量异常")
	}
	if args[1] == p.reject {
		if p.rejectReply != "" {
			return p.rejectReply, nil
		}
		return refused, nil
	}
	if args[1] == p.emptyTopic {
		return zeroSubscribers, nil
	}
	select {
	case p.inbox[args[1]] <- args[2]:
		if p.replies != nil {
			select {
			case <-p.replies:
			case <-time.After(2 * time.Second):
				return "", errors.New("等待发布回执超时")
			}
		}
		return accepted, nil
	default:
		return "", fmt.Errorf("本地队列不存在或已满 %q", args[1])
	}
}

func readCommand(r *bufio.Reader) ([]string, error) {
	n, err := readSize(r, '*', 16)
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		size, err := readSize(r, '$', 4096)
		if err != nil {
			return nil, errors.New("RESP 参数长度无效")
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil || string(buf[size:]) != "\r\n" {
			return nil, errors.New("RESP 参数不完整")
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

func readSize(r *bufio.Reader, prefix byte, limit int) (int, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, io.EOF) && len(line) > 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if err != nil {
		return 0, err
	}
	if len(line) < 4 || line[0] != prefix || line[len(line)-2] != '\r' {
		return 0, errors.New("RESP 头格式错误")
	}
	size, err := strconv.Atoi(string(line[1 : len(line)-2]))
	if err != nil || size <= 0 || size > limit {
		return 0, errors.New("RESP 长度超出本地演示范围")
	}
	return size, nil
}
