// Package client exposes a formal Mercury client facade backed by Worker.Exchange
// with injected Session and ClientDialog (no global Mercury configuration required).
//
// Callbacks (OnNotice, OnPush) run synchronously on the receive path without
// holding internal locks and MUST NOT block. Concurrent or reentrant request /
// receive calls on the same Client fail fast with ErrBusy instead of deadlocking.
// Once a send fails or an in-flight request terminates without a validated
// matching reply, the Client becomes permanently desynced (ErrDesynced) and
// rejects further guild / ReceiveNotice calls without touching the transport;
// callers must open a new connection and Client and query state by original ID.
package client

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	guildtask "github.com/go-pantheon/roma/mercury/internal/task/guild"
	"github.com/go-pantheon/roma/mercury/internal/worker"
	"github.com/go-pantheon/roma/pkg/clientwire"
)

// DefaultNoticeLimit is the default maximum number of recent notices retained
// in memory by Notices().
const DefaultNoticeLimit = worker.DefaultNoticeLimit

// ErrBusy is returned immediately when a concurrent or reentrant exchange /
// idle-receive operation is attempted on a Client that already has an active
// operation in flight.
var ErrBusy = errors.New("mercury client busy: concurrent or reentrant operation rejected")

// ErrDesynced indicates that the underlying connection may have lost protocol
// synchronization after entering transport send (or receiving a corrupt /
// unexpected stream frame) and MUST NOT be reused. The first failure wraps both
// ErrDesynced and its underlying cause for errors.Is checks; subsequent calls
// fail fast with the latched error without reading or writing the transport.
// Callers must open a new connection and Client and query by original ID rather
// than automatically retrying uncertain writes.
var ErrDesynced = worker.ErrDesynced

// Notice is one validated mod=7 public announcement received by the client.
type Notice = worker.Notice

// GuildReply is the decoded compact binary reply for a mod=8 guild operation.
type GuildReply = clientwire.GuildReply

// GuildParticipant identifies one guild member or applicant.
type GuildParticipant = clientwire.GuildParticipant

// Config injects transport, session, and callbacks for a standalone Mercury Client.
// OnNotice and OnPush callbacks MUST NOT block; they are invoked in strict
// arrival order without holding locks.
type Config struct {
	UID             int64
	Logger          *slog.Logger
	Session         xnet.Session
	Dialog          xnet.ClientDialog
	ExchangeTimeout time.Duration
	NoticeLimit     int
	OnNotice        func(Notice)
	OnPush          func(*clipkt.Packet)
}

// Client wraps a formal Mercury Worker to execute guild operations and receive
// ordered public announcements over an injected ClientDialog.
type Client struct {
	inFlight atomic.Bool
	w        *worker.Worker
}

// New constructs a formal Mercury Client without reading global Mercury config.
func New(cfg Config) (*Client, error) {
	var opts []worker.DialogOption
	if cfg.ExchangeTimeout > 0 {
		opts = append(opts, worker.WithExchangeTimeout(cfg.ExchangeTimeout))
	}
	if cfg.NoticeLimit > 0 {
		opts = append(opts, worker.WithNoticeLimit(cfg.NoticeLimit))
	}
	if cfg.OnNotice != nil {
		opts = append(opts, worker.WithNoticeHandler(cfg.OnNotice))
	}
	if cfg.OnPush != nil {
		opts = append(opts, worker.WithPushHandler(cfg.OnPush))
	}
	w, err := worker.NewDialogWorker(cfg.UID, cfg.Logger, cfg.Session, cfg.Dialog, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{w: w}, nil
}

func (c *Client) UID() int64 {
	return c.w.UID()
}

func (c *Client) CreateGuild(ctx context.Context, guildID int64) (GuildReply, error) {
	return c.exchangeGuild(ctx, guildtask.NewCreateTask(guildID, nil))
}

func (c *Client) ApplyGuild(ctx context.Context, guildID int64) (GuildReply, error) {
	return c.exchangeGuild(ctx, guildtask.NewApplyTask(guildID, nil))
}

func (c *Client) ApproveGuild(ctx context.Context, guildID, targetUID int64) (GuildReply, error) {
	return c.exchangeGuild(ctx, guildtask.NewApproveTask(guildID, targetUID, nil))
}

func (c *Client) GuildDetail(ctx context.Context, guildID int64) (GuildReply, error) {
	return c.exchangeGuild(ctx, guildtask.NewDetailTask(guildID, nil))
}

// ReceiveNotice explicitly receives one validated mod=7 announcement when no
// request is in flight, reusing formal decode validation and overall timeout.
func (c *Client) ReceiveNotice(ctx context.Context) (Notice, error) {
	if !c.inFlight.CompareAndSwap(false, true) {
		return Notice{}, ErrBusy
	}
	defer c.inFlight.Store(false)
	return c.w.ReceiveNotice(ctx)
}

func (c *Client) exchangeGuild(ctx context.Context, t *guildtask.Task) (GuildReply, error) {
	if !c.inFlight.CompareAndSwap(false, true) {
		return GuildReply{}, ErrBusy
	}
	defer c.inFlight.Store(false)
	if err := c.w.Exchange(ctx, t); err != nil {
		return GuildReply{}, err
	}
	reply, ok := t.Reply()
	if !ok {
		return GuildReply{}, errors.New("guild task completed without decoded reply")
	}
	return reply, nil
}

// Notices returns a snapshot of the bounded most recent validated mod=7
// announcements in arrival order. Safe to call from OnNotice callbacks.
func (c *Client) Notices() []Notice {
	return c.w.Notices()
}

func (c *Client) SentCount() uint32   { return c.w.SentMsgCount.Load() }
func (c *Client) RecvCount() uint32   { return c.w.RecvMsgCount.Load() }
func (c *Client) PushCount() uint32   { return c.w.PushMsgCount.Load() }
func (c *Client) NoticeCount() uint32 { return c.w.NoticeCount.Load() }

func (c *Client) Stop(ctx context.Context) error {
	return c.w.Stop(ctx)
}
