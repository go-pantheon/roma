// Command roma-service runs a two-account room flow against a configured development environment.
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

func main() {
	if len(os.Args) != 2 || os.Args[1] == "" {
		fmt.Fprintln(os.Stderr, "用法: roma-service 配置文件")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "服务模式失败 ·", err)
		os.Exit(1)
	}
}

func run(parent context.Context, path string) error {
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
	fmt.Printf("开发服务 · 房间 %d · 将登录两个账号并写入房间数据\n", cfg.RoomID)
	a, err := client.Login(ctx, cfg.AccountURL, cfg.Color, owner.user, owner.password)
	if err != nil {
		return errors.New("房主登录失败，请检查账号与 Lares 地址")
	}
	b, err := client.Login(ctx, cfg.AccountURL, cfg.Color, guest.user, guest.password)
	if err != nil {
		return errors.New("访客登录失败，请检查账号与 Lares 地址")
	}
	if a.UID() == b.UID() {
		return errors.New("两次登录指向同一用户")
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
