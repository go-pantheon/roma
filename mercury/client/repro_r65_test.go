package client_test

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/mercury/client"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func marshalTestPacket(t *testing.T, p *clipkt.Packet) xnet.Pack {
	t.Helper()
	raw, err := proto.Marshal(p)
	require.NoError(t, err)
	return raw
}

func encodeTestGuildOK(ver int64, role byte, members []clientwire.GuildParticipant) []byte {
	buf := make([]byte, 0, 13+16*len(members))
	buf = append(buf, clientwire.GuildWireVersion, clientwire.GuildCodeOK)
	buf = binary.BigEndian.AppendUint64(buf, uint64(ver))
	buf = append(buf, role, byte(len(members)))
	for _, m := range members {
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.SID))
	}
	buf = append(buf, 0)
	return buf
}

func assertAllPublicMethodsRejectedDesynced(t *testing.T, cli *client.Client, wantFirst error) {
	t.Helper()
	ctx := t.Context()

	_, err := cli.CreateGuild(ctx, 72)
	require.ErrorIs(t, err, client.ErrDesynced)
	if wantFirst != nil {
		require.ErrorIs(t, err, wantFirst)
	}
	_, err = cli.ApplyGuild(ctx, 72)
	require.ErrorIs(t, err, client.ErrDesynced)
	if wantFirst != nil {
		require.ErrorIs(t, err, wantFirst)
	}
	_, err = cli.ApproveGuild(ctx, 72, 18)
	require.ErrorIs(t, err, client.ErrDesynced)
	if wantFirst != nil {
		require.ErrorIs(t, err, wantFirst)
	}
	_, err = cli.GuildDetail(ctx, 72)
	require.ErrorIs(t, err, client.ErrDesynced)
	if wantFirst != nil {
		require.ErrorIs(t, err, wantFirst)
	}
	_, err = cli.ReceiveNotice(ctx)
	require.ErrorIs(t, err, client.ErrDesynced)
	if wantFirst != nil {
		require.ErrorIs(t, err, wantFirst)
	}
}

func TestClientDesyncAfterPostSendTimeoutWithAndWithoutLateReply(t *testing.T) {
	t.Parallel()

	t.Run("timeout_with_late_reply_blocks_reuse_and_preserves_old_packet", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sendCount atomic.Int32
			var lateReply xnet.Pack
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 4),
				onSend: func(req *clipkt.Packet, _ chan<- xnet.Pack) error {
					sendCount.Add(1)
					lateReply = marshalTestPacket(t, &clipkt.Packet{
						Mod:     req.Mod,
						Seq:     req.Seq,
						Index:   req.Index,
						RouteId: req.RouteId,
						Obj:     req.RouteId,
						Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeNotFound),
					})
					return nil
				},
			}
			cli, err := client.New(client.Config{
				UID:             17,
				Logger:          slog.New(slog.DiscardHandler),
				Session:         xnet.DefaultSession(),
				Dialog:          dlg,
				ExchangeTimeout: 50 * time.Millisecond,
			})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.GuildDetail(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, int32(1), sendCount.Load())

			// Late reply for call #1 arrives after timeout.
			dlg.recv <- lateReply
			require.Len(t, dlg.recv, 1)

			assertAllPublicMethodsRejectedDesynced(t, cli, context.DeadlineExceeded)
			require.Equal(t, int32(1), sendCount.Load())
			require.Equal(t, uint32(1), cli.SentCount())
			require.Zero(t, cli.RecvCount())
			require.Len(t, dlg.recv, 1, "old late reply must not be consumed")
		})
	})

	t.Run("timeout_without_late_reply_blocks_reuse_and_recovers_on_new_client", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sendCount atomic.Int32
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 4),
				onSend: func(_ *clipkt.Packet, _ chan<- xnet.Pack) error {
					sendCount.Add(1)
					return nil
				},
			}
			cli, err := client.New(client.Config{
				UID:             17,
				Logger:          slog.New(slog.DiscardHandler),
				Session:         xnet.DefaultSession(),
				Dialog:          dlg,
				ExchangeTimeout: 50 * time.Millisecond,
			})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.CreateGuild(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorIs(t, err, context.DeadlineExceeded)

			assertAllPublicMethodsRejectedDesynced(t, cli, context.DeadlineExceeded)
			require.Equal(t, int32(1), sendCount.Load())
			require.Equal(t, uint32(1), cli.SentCount())
			require.Zero(t, cli.RecvCount())

			// Recovery: new connection and new Client query original guild ID cleanly.
			freshDlg := &stubDialog{
				recv: make(chan xnet.Pack, 2),
				onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
					recv <- marshalTestPacket(t, &clipkt.Packet{
						Mod:     req.Mod,
						Seq:     req.Seq,
						Index:   req.Index,
						RouteId: req.RouteId,
						Obj:     req.RouteId,
						Data:    encodeTestGuildOK(1, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}),
					})
					return nil
				},
			}
			freshCli, err := client.New(client.Config{
				UID:     17,
				Logger:  slog.New(slog.DiscardHandler),
				Session: xnet.DefaultSession(),
				Dialog:  freshDlg,
			})
			require.NoError(t, err)
			defer func() { _ = freshCli.Stop(t.Context()) }()

			got, err := freshCli.GuildDetail(t.Context(), 72)
			require.NoError(t, err)
			require.Equal(t, clientwire.GuildCodeOK, got.Code)
			require.EqualValues(t, 1, got.Version)
		})
	})
}

func TestClientDesyncTriggersAndNoticesDoNotMatch(t *testing.T) {
	t.Parallel()

	t.Run("send_error_desyncs_and_retains_cause", func(t *testing.T) {
		t.Parallel()
		errSendBoom := errors.New("transport write broken")
		var sendCount atomic.Int32
		dlg := &stubDialog{
			recv: make(chan xnet.Pack, 2),
			onSend: func(_ *clipkt.Packet, _ chan<- xnet.Pack) error {
				sendCount.Add(1)
				return errSendBoom
			},
		}
		dlg.recv <- marshalTestPacket(t, &clipkt.Packet{
			Mod:  clientwire.AnnouncementMod,
			Seq:  clientwire.AnnouncementSeq,
			Data: []byte("滞留公告"),
		})
		cli, err := client.New(client.Config{
			UID:    17,
			Logger: slog.New(slog.DiscardHandler),
			Dialog: dlg,
		})
		require.NoError(t, err)
		defer func() { _ = cli.Stop(t.Context()) }()

		_, err = cli.CreateGuild(t.Context(), 72)
		require.ErrorIs(t, err, client.ErrDesynced)
		require.ErrorIs(t, err, errSendBoom)

		assertAllPublicMethodsRejectedDesynced(t, cli, errSendBoom)
		require.Equal(t, int32(1), sendCount.Load())
		require.Len(t, dlg.recv, 1)
	})

	t.Run("wait_cancel_disconnect_mismatch_and_payload_validation_failure_desync", func(t *testing.T) {
		t.Parallel()

		t.Run("cancel_while_waiting", func(t *testing.T) {
			t.Parallel()
			var sendCount atomic.Int32
			sentCh := make(chan struct{})
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 2),
				onSend: func(_ *clipkt.Packet, _ chan<- xnet.Pack) error {
					sendCount.Add(1)
					close(sentCh)
					return nil
				},
			}
			cli, err := client.New(client.Config{
				UID:             17,
				Logger:          slog.New(slog.DiscardHandler),
				Dialog:          dlg,
				ExchangeTimeout: 5 * time.Second,
			})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				_, callErr := cli.GuildDetail(ctx, 72)
				done <- callErr
			}()
			<-sentCh
			cancel()
			err = <-done
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorIs(t, err, context.Canceled)

			dlg.recv <- marshalTestPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("未读旧包")})
			assertAllPublicMethodsRejectedDesynced(t, cli, context.Canceled)
			require.Equal(t, int32(1), sendCount.Load())
			require.Len(t, dlg.recv, 1)
		})

		t.Run("stream_closed_during_wait", func(t *testing.T) {
			t.Parallel()
			var sendCount atomic.Int32
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 1),
				onSend: func(_ *clipkt.Packet, _ chan<- xnet.Pack) error {
					sendCount.Add(1)
					return nil
				},
			}
			close(dlg.recv)
			cli, err := client.New(client.Config{
				UID:    17,
				Logger: slog.New(slog.DiscardHandler),
				Dialog: dlg,
			})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.GuildDetail(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorContains(t, err, "disconnected")

			assertAllPublicMethodsRejectedDesynced(t, cli, nil)
			require.Equal(t, int32(1), sendCount.Load())
		})

		t.Run("correlation_mismatch_desyncs", func(t *testing.T) {
			t.Parallel()
			var sendCount atomic.Int32
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 2),
				onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
					sendCount.Add(1)
					recv <- marshalTestPacket(t, &clipkt.Packet{
						Mod:     req.Mod,
						Seq:     req.Seq,
						Index:   req.Index + 1,
						RouteId: req.RouteId,
						Obj:     req.RouteId,
						Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeNotFound),
					})
					return nil
				},
			}
			cli, err := client.New(client.Config{UID: 17, Logger: slog.New(slog.DiscardHandler), Dialog: dlg})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.GuildDetail(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorContains(t, err, "index mismatch")

			dlg.recv <- marshalTestPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("后续滞留包")})
			assertAllPublicMethodsRejectedDesynced(t, cli, nil)
			require.Equal(t, int32(1), sendCount.Load())
			require.Len(t, dlg.recv, 1)
		})

		t.Run("payload_business_validation_failure_with_done_true_desyncs", func(t *testing.T) {
			t.Parallel()
			var sendCount atomic.Int32
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 2),
				onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
					sendCount.Add(1)
					// Header/index/route/obj all match, but CreateGuild OK reports Visitor role.
					recv <- marshalTestPacket(t, &clipkt.Packet{
						Mod:     req.Mod,
						Seq:     req.Seq,
						Index:   req.Index,
						RouteId: req.RouteId,
						Obj:     req.RouteId,
						Data:    encodeTestGuildOK(1, clientwire.GuildRoleVisitor, nil),
					})
					return nil
				},
			}
			cli, err := client.New(client.Config{UID: 17, Logger: slog.New(slog.DiscardHandler), Dialog: dlg})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.CreateGuild(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorContains(t, err, "leader role")

			dlg.recv <- marshalTestPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("滞留包")})
			assertAllPublicMethodsRejectedDesynced(t, cli, nil)
			require.Equal(t, int32(1), sendCount.Load())
			require.Len(t, dlg.recv, 1)
		})
	})

	t.Run("interleaved_notice_and_push_do_not_count_as_matching_reply", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var sendCount atomic.Int32
			pushData, err := proto.Marshal(&climsg.SCPushSyncUser{})
			require.NoError(t, err)
			dlg := &stubDialog{
				recv: make(chan xnet.Pack, 4),
				onSend: func(_ *clipkt.Packet, recv chan<- xnet.Pack) error {
					sendCount.Add(1)
					recv <- marshalTestPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("插播公告")})
					recv <- marshalTestPacket(t, &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_PushSyncUser), Data: pushData})
					return nil
				},
			}
			cli, err := client.New(client.Config{
				UID:             17,
				Logger:          slog.New(slog.DiscardHandler),
				Dialog:          dlg,
				ExchangeTimeout: 50 * time.Millisecond,
			})
			require.NoError(t, err)
			defer func() { _ = cli.Stop(t.Context()) }()

			_, err = cli.GuildDetail(t.Context(), 72)
			require.ErrorIs(t, err, client.ErrDesynced)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, uint32(1), cli.NoticeCount())
			require.Equal(t, uint32(2), cli.PushCount())

			assertAllPublicMethodsRejectedDesynced(t, cli, context.DeadlineExceeded)
			require.Equal(t, int32(1), sendCount.Load())
		})
	})
}

func TestClientControlsAllowReuseAfterNonDesyncFailures(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var sendCount atomic.Int32
		businessCodes := []byte{
			clientwire.GuildCodeForbidden,
			clientwire.GuildCodeConflict,
			clientwire.GuildCodeFull,
			clientwire.GuildCodeNotFound,
			clientwire.GuildCodeUnavailable,
			clientwire.GuildCodeInvalid,
		}
		dlg := &stubDialog{
			recv: make(chan xnet.Pack, 4),
			onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
				n := int(sendCount.Add(1))
				if n <= len(businessCodes) {
					recv <- marshalTestPacket(t, &clipkt.Packet{
						Mod:     req.Mod,
						Seq:     req.Seq,
						Index:   req.Index,
						RouteId: req.RouteId,
						Obj:     req.RouteId,
						Data:    clientwire.EncodeGuildErrorReply(businessCodes[n-1]),
					})
					return nil
				}
				recv <- marshalTestPacket(t, &clipkt.Packet{
					Mod:     req.Mod,
					Seq:     req.Seq,
					Index:   req.Index,
					RouteId: req.RouteId,
					Obj:     req.RouteId,
					Data:    encodeTestGuildOK(1, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}),
				})
				return nil
			},
		}
		cli, err := client.New(client.Config{
			UID:             17,
			Logger:          slog.New(slog.DiscardHandler),
			Session:         xnet.DefaultSession(),
			Dialog:          dlg,
			ExchangeTimeout: 30 * time.Millisecond,
		})
		require.NoError(t, err)
		defer func() { _ = cli.Stop(t.Context()) }()

		// 1. Pre-send canceled context must NOT send or desync.
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = cli.CreateGuild(canceledCtx, 72)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, client.ErrDesynced)
		require.Zero(t, sendCount.Load())

		// 2. Pre-send invalid arguments must NOT send or desync.
		_, err = cli.CreateGuild(t.Context(), 0)
		require.Error(t, err)
		require.NotErrorIs(t, err, client.ErrDesynced)
		_, err = cli.ApplyGuild(t.Context(), -72)
		require.Error(t, err)
		require.NotErrorIs(t, err, client.ErrDesynced)
		_, err = cli.ApproveGuild(t.Context(), 72, 0)
		require.Error(t, err)
		require.NotErrorIs(t, err, client.ErrDesynced)
		_, err = cli.GuildDetail(t.Context(), 0)
		require.Error(t, err)
		require.NotErrorIs(t, err, client.ErrDesynced)
		require.Zero(t, sendCount.Load())

		// 3. Idle ReceiveNotice timeout must NOT desync.
		_, err = cli.ReceiveNotice(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, client.ErrDesynced)
		require.Zero(t, sendCount.Load())

		// 4. Matched non-zero business rejections (1..6) must allow reuse.
		for _, wantCode := range businessCodes {
			got, callErr := cli.GuildDetail(t.Context(), 72)
			require.NoError(t, callErr)
			require.Equal(t, wantCode, got.Code)
		}

		// 5. Subsequent valid guild call and idle ReceiveNotice both succeed.
		okReply, err := cli.GuildDetail(t.Context(), 72)
		require.NoError(t, err)
		require.Equal(t, clientwire.GuildCodeOK, okReply.Code)
		require.EqualValues(t, 1, okReply.Version)
		require.Equal(t, int32(len(businessCodes)+1), sendCount.Load())

		dlg.recv <- marshalTestPacket(t, &clipkt.Packet{
			Mod:  clientwire.AnnouncementMod,
			Seq:  clientwire.AnnouncementSeq,
			Data: []byte("对照后公告"),
		})
		notice, err := cli.ReceiveNotice(t.Context())
		require.NoError(t, err)
		require.Equal(t, "对照后公告", notice.Text)
	})
}

type clientHookLogHandler struct {
	onRecord func(msg string)
}

func (h *clientHookLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *clientHookLogHandler) Handle(_ context.Context, r slog.Record) error {
	if h.onRecord != nil {
		h.onRecord(r.Message)
	}
	return nil
}
func (h *clientHookLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *clientHookLogHandler) WithGroup(string) slog.Handler      { return h }

type raceIdleDialog struct {
	xnet.ClientDialog
	recv      chan xnet.Pack
	onReceive func()
	sendCount atomic.Int32
}

func (d *raceIdleDialog) Send(_ xnet.Pack) error {
	d.sendCount.Add(1)
	return nil
}

func (d *raceIdleDialog) Receive() <-chan xnet.Pack {
	if d.onReceive != nil {
		d.onReceive()
	}
	return d.recv
}

func TestClientCancelInRequestLogDoesNotSendOrDesync(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	var requLogs atomic.Int32
	var sendCount atomic.Int32
	dlg := &stubDialog{
		recv: make(chan xnet.Pack, 4),
		onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
			sendCount.Add(1)
			recv <- marshalTestPacket(t, &clipkt.Packet{
				Mod:     req.Mod,
				Seq:     req.Seq,
				Index:   req.Index,
				RouteId: req.RouteId,
				Obj:     req.RouteId,
				Data:    encodeTestGuildOK(2, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}),
			})
			return nil
		},
	}
	cli, err := client.New(client.Config{
		UID: 17,
		Logger: slog.New(&clientHookLogHandler{
			onRecord: func(msg string) {
				if msg == "[REQU]" && requLogs.Add(1) == 1 {
					cancel()
				}
			},
		}),
		Session: xnet.DefaultSession(),
		Dialog:  dlg,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Stop(t.Context()) }()

	_, err = cli.CreateGuild(ctx, 72)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, client.ErrDesynced)
	require.Equal(t, int32(1), requLogs.Load())
	require.Zero(t, sendCount.Load())
	require.Zero(t, cli.SentCount())

	// Same Client remains reusable and executes CreateGuild cleanly once.
	got, err := cli.CreateGuild(t.Context(), 72)
	require.NoError(t, err)
	require.Equal(t, clientwire.GuildCodeOK, got.Code)
	require.EqualValues(t, 2, got.Version)
	require.Equal(t, int32(1), sendCount.Load())
	require.Equal(t, uint32(1), cli.SentCount())
}

func TestClientCancelInResponseLogDesyncsInsteadOfReturningSuccess(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	var respLogs atomic.Int32
	var sendCount atomic.Int32
	dlg := &stubDialog{
		recv: make(chan xnet.Pack, 4),
		onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
			sendCount.Add(1)
			recv <- marshalTestPacket(t, &clipkt.Packet{
				Mod:     req.Mod,
				Seq:     req.Seq,
				Index:   req.Index,
				RouteId: req.RouteId,
				Obj:     req.RouteId,
				Data:    encodeTestGuildOK(1, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}),
			})
			return nil
		},
	}
	cli, err := client.New(client.Config{
		UID: 17,
		Logger: slog.New(&clientHookLogHandler{
			onRecord: func(msg string) {
				if msg == "[RESP]" && respLogs.Add(1) == 1 {
					cancel()
				}
			},
		}),
		Session: xnet.DefaultSession(),
		Dialog:  dlg,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Stop(t.Context()) }()

	got, err := cli.CreateGuild(ctx, 72)
	require.ErrorIs(t, err, client.ErrDesynced)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, got.Version)
	require.Equal(t, int32(1), respLogs.Load())
	require.Equal(t, int32(1), sendCount.Load())

	dlg.recv <- marshalTestPacket(t, &clipkt.Packet{
		Mod:  clientwire.AnnouncementMod,
		Seq:  clientwire.AnnouncementSeq,
		Data: []byte("失同步后滞留公告"),
	})
	assertAllPublicMethodsRejectedDesynced(t, cli, context.Canceled)
	require.Equal(t, int32(1), sendCount.Load())
	require.Len(t, dlg.recv, 1)
}

func TestClientIdleCancelWithCorruptFrameNeverAllowsReuseAfterConsume(t *testing.T) {
	t.Parallel()

	const iterations = 128
	consumed := 0
	for range iterations {
		ctx, cancel := context.WithCancel(t.Context())
		dlg := &raceIdleDialog{
			recv:      make(chan xnet.Pack, 1),
			onReceive: cancel,
		}
		dlg.recv <- xnet.Pack{0xff, 0xff, 0xff}

		cli, err := client.New(client.Config{
			UID:             17,
			Logger:          slog.New(slog.DiscardHandler),
			Session:         xnet.DefaultSession(),
			Dialog:          dlg,
			ExchangeTimeout: time.Second,
		})
		require.NoError(t, err)

		_, recvErr := cli.ReceiveNotice(ctx)
		if len(dlg.recv) == 0 {
			consumed++
			require.ErrorIs(t, recvErr, client.ErrDesynced)
			assertAllPublicMethodsRejectedDesynced(t, cli, nil)
			require.Zero(t, dlg.sendCount.Load())
			require.Zero(t, cli.SentCount())
		} else {
			require.ErrorIs(t, recvErr, context.Canceled)
			require.NotErrorIs(t, recvErr, client.ErrDesynced)
		}
		require.NoError(t, cli.Stop(t.Context()))
	}
	require.Positive(t, consumed)
}
