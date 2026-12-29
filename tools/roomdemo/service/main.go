// Command roma-service creates or inspects a room in a configured development environment.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/roomdemo/service/config"
)

type identity struct{ user, password string }

func checkIdentities(owner, guest identity) error {
	for _, v := range []identity{owner, guest} {
		if strings.TrimSpace(v.user) != v.user || strings.TrimSpace(v.password) != v.password ||
			!utf8.ValidString(v.user) || !utf8.ValidString(v.password) || v.user == "" || v.password == "" || owner.user == guest.user {
			return errors.New("请设置两组不同账号的 PANTHEON_OWNER_* 和 PANTHEON_GUEST_* 环境变量，不能留空或带首尾空白")
		}
	}
	return nil
}

func parseArgs(args []string) (path string, inspect bool, ok bool) {
	if len(args) == 2 && args[0] == "--inspect" {
		inspect = true
		args = args[1:]
	}
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" || strings.HasPrefix(args[0], "-") {
		return "", false, false
	}
	return args[0], inspect, true
}

func main() {
	path, inspect, ok := parseArgs(os.Args[1:])
	if !ok {
		fmt.Fprintln(os.Stderr, "用法: roma-service [--inspect] 配置文件")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, path, inspect)
	stop()
	if err != nil {
		if inspect {
			fmt.Fprintln(os.Stderr, "查房未确认 ·", err)
		} else {
			fmt.Fprintln(os.Stderr, "服务模式失败 ·", err)
		}
		os.Exit(1)
	}
}

func run(parent context.Context, path string, inspect bool) error {
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("配置错误 · %w", err)
	}
	owner := identity{os.Getenv("PANTHEON_OWNER_USER"), os.Getenv("PANTHEON_OWNER_PASSWORD")}
	guest := identity{os.Getenv("PANTHEON_GUEST_USER"), os.Getenv("PANTHEON_GUEST_PASSWORD")}
	if err = checkIdentities(owner, guest); err != nil {
		return err
	}
	keys, err := client.LoadCredentialsFrom(cfg.ClientKey, cfg.ServerCert)
	if err != nil {
		return errors.New("请检查 client_key 和 server_cert 的文件与证书有效期")
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	if !inspect {
		fmt.Printf("开发服务 · 房间 %d · 将登录两个账号并写入房间数据\n", cfg.RoomID)
	}
	a, err := client.Login(ctx, cfg.AccountURL, cfg.Color, owner.user, owner.password)
	if err != nil {
		return errors.New("房主登录失败，请检查账号与 Lares 地址")
	}
	b, err := client.Login(ctx, cfg.AccountURL, cfg.Color, guest.user, guest.password)
	if err != nil {
		return errors.New("访客登录失败，请检查账号与 Lares 地址")
	}
	if a.UID() <= 0 || b.UID() <= 0 {
		return errors.New("登录身份无效")
	}
	if a.UID() == b.UID() {
		return errors.New("两次登录指向同一用户")
	}
	if inspect {
		return inspectSession(ctx, cfg, keys, a, b.UID())
	}
	if err = play(ctx, cfg, keys, a, b); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return errors.New("操作中止，请按原房号核对结果")
	}
	_, err = fmt.Printf("完成 · 房间 %d · 已建房、申请并批准，双方重读一致，成员 2 人，待审 0 人\n", cfg.RoomID)
	return err
}

func inspectSession(ctx context.Context, cfg config.Config, keys *client.Credentials, account *client.Account, guestID int64) error {
	owner, err := client.ConnectTCP(ctx, cfg.GateTCP, account, keys, cfg.ServerID)
	if err != nil {
		return errors.New("房主网关握手失败")
	}
	state, err := inspectRoom(ctx, owner, guestID, cfg.RoomID, cfg.RoomType)
	closeErr := owner.Close()
	if err != nil {
		return err
	}
	if closeErr != nil || ctx.Err() != nil {
		return errors.New("查询中止，请保留原房号，勿重放写入")
	}
	_, err = fmt.Printf("只读查询 · 房间 %d · %s\n", cfg.RoomID, state)
	return err
}

func play(ctx context.Context, cfg config.Config, keys *client.Credentials, a, b *client.Account) (err error) {
	owner, err := client.ConnectTCP(ctx, cfg.GateTCP, a, keys, cfg.ServerID)
	if err != nil {
		return errors.New("房主网关握手失败")
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	guest, err := client.ConnectTCP(ctx, cfg.GateTCP, b, keys, cfg.ServerID)
	if err != nil {
		return errors.New("访客网关握手失败")
	}
	defer func() { err = errors.Join(err, guest.Close()) }()
	if err = roomFlow(ctx, owner, guest, cfg.RoomID, cfg.RoomType); err != nil {
		return fmt.Errorf("%w。请按原房号核对已写入的数据，勿直接重跑", err)
	}
	return nil
}
