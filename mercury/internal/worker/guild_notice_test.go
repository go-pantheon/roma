package worker

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/compress"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/task"
	guildtask "github.com/go-pantheon/roma/mercury/internal/task/guild"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type scriptedDialog struct {
	xnet.ClientDialog
	onSend func(req *clipkt.Packet, recv chan<- xnet.Pack) error
	recv   chan xnet.Pack
	sent   []*clipkt.Packet
}

func newScriptedDialog(buf int, onSend func(req *clipkt.Packet, recv chan<- xnet.Pack) error) *scriptedDialog {
	return &scriptedDialog{
		onSend: onSend,
		recv:   make(chan xnet.Pack, buf),
	}
}

func (d *scriptedDialog) Send(raw xnet.Pack) error {
	p := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, p); err != nil {
		return err
	}
	d.sent = append(d.sent, p)
	if d.onSend != nil {
		return d.onSend(p, d.recv)
	}
	return nil
}

func (d *scriptedDialog) Receive() <-chan xnet.Pack {
	return d.recv
}

func mustMarshalPacket(t *testing.T, p *clipkt.Packet) xnet.Pack {
	t.Helper()
	raw, err := proto.Marshal(p)
	require.NoError(t, err)
	return raw
}

func encodeGuildOK(ver int64, role byte, members, applicants []clientwire.GuildParticipant) []byte {
	buf := make([]byte, 0, 13+16*(len(members)+len(applicants)))
	buf = append(buf, clientwire.GuildWireVersion, clientwire.GuildCodeOK)
	buf = binary.BigEndian.AppendUint64(buf, uint64(ver))
	buf = append(buf, role, byte(len(members)))
	for _, m := range members {
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.SID))
	}
	buf = append(buf, byte(len(applicants)))
	for _, a := range applicants {
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.SID))
	}
	return buf
}

func TestGuildAndNoticeInterleavingPreservesOrderAndLogsCleanly(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var gotNotices []string
	var gotPushes []*clipkt.Packet
	okPayload := encodeGuildOK(1, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}, nil)
	pushData, err := proto.Marshal(&climsg.SCPushSyncUser{})
	require.NoError(t, err)

	dlg := newScriptedDialog(8, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
		require.EqualValues(t, clientwire.GuildMod, req.Mod)
		require.EqualValues(t, clientwire.GuildSeqCreate, req.Seq)
		require.EqualValues(t, 72, req.RouteId)
		require.Zero(t, req.Obj)
		require.Positive(t, req.Index)

		// Interleave two consecutive notices and a legacy 1..6 push before the guild reply.
		recv <- mustMarshalPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("公告一：开服")})
		recv <- mustMarshalPacket(t, &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_PushSyncUser), Data: pushData})
		recv <- mustMarshalPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("公告二：维护")})
		recv <- mustMarshalPacket(t, &clipkt.Packet{
			Mod:     req.Mod,
			Seq:     req.Seq,
			Index:   req.Index,
			RouteId: req.RouteId,
			Obj:     req.RouteId,
			Data:    okPayload,
		})
		return nil
	})

	w, err := NewDialogWorker(17, logger, xnet.DefaultSession(), dlg,
		WithNoticeHandler(func(n Notice) { gotNotices = append(gotNotices, n.Text) }),
		WithPushHandler(func(p *clipkt.Packet) { gotPushes = append(gotPushes, p) }),
	)
	require.NoError(t, err)

	gt := guildtask.NewCreateTask(72, nil)
	require.NoError(t, w.Exchange(t.Context(), gt))

	reply, ok := gt.Reply()
	require.True(t, ok)
	require.Equal(t, clientwire.GuildCodeOK, reply.Code)
	require.EqualValues(t, 1, reply.Version)
	require.Equal(t, clientwire.GuildRoleLeader, reply.Role)
	require.Equal(t, []string{"公告一：开服", "公告二：维护"}, gotNotices)
	require.Len(t, w.Notices(), 2)
	require.Equal(t, "公告一：开服", w.Notices()[0].Text)
	require.Equal(t, "公告二：维护", w.Notices()[1].Text)
	require.Len(t, gotPushes, 1)
	require.EqualValues(t, climod.ModuleID_User, gotPushes[0].Mod)
	require.EqualValues(t, cliseq.UserSeq_PushSyncUser, gotPushes[0].Seq)
	require.Equal(t, uint32(3), w.PushMsgCount.Load())
	require.Equal(t, uint32(2), w.NoticeCount.Load())
	require.Equal(t, uint32(1), w.RecvMsgCount.Load())
	// Binary/announcement frames must bypass protobuf codec logging.
	require.NotContains(t, logBuf.String(), "level=ERROR")
	require.NotContains(t, logBuf.String(), "module not found")
}

func TestGuildRejectsInvalidRouteAndCorrelation(t *testing.T) {
	t.Parallel()

	dlg := newScriptedDialog(4, nil)
	w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
	require.NoError(t, err)

	// Zero or negative guild ID must never fall back to UID=17 and must not consume index.
	require.Error(t, w.Exchange(t.Context(), guildtask.NewCreateTask(0, nil)))
	require.Error(t, w.Exchange(t.Context(), guildtask.NewDetailTask(-72, nil)))
	require.Error(t, w.Exchange(t.Context(), guildtask.NewApproveTask(72, 0, nil)))
	require.Zero(t, w.session.CSIndex())
	require.Empty(t, dlg.sent)

	badReplies := []struct {
		name  string
		build func(req *clipkt.Packet) *clipkt.Packet
	}{
		{
			name: "wrong_index",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index + 1, RouteId: 72, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "zero_index",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: 0, RouteId: 72, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "wrong_route",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 73, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "wrong_obj",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 72, Obj: 73, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "wrong_seq",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: clientwire.GuildSeqApply, Index: req.Index, RouteId: 72, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "invalid_code_7",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 72, Obj: 72, Data: []byte{1, 7}}
			},
		},
		{
			name: "compressed_guild_rejected_before_decompress",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				compressed, ok, err := compress.Compress(make([]byte, (4<<20)+1))
				require.NoError(t, err)
				require.True(t, ok)
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 72, Obj: 72, Compress: true, Data: compressed}
			},
		},
		{
			name: "fragmented_guild_rejected",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 72, Obj: 72, FragId: 1, FragCount: 2, Data: []byte{1, 5}}
			},
		},
		{
			name: "wrong_conn_id",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, ConnId: req.ConnId + 1, RouteId: 72, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "nonzero_ver_rejected",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Ver: 1, Index: req.Index, RouteId: 72, Obj: 72, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "nonzero_data_version_rejected",
			build: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: 72, Obj: 72, DataVersion: 1, Data: []byte{1, 5}}
			},
		},
	}

	for _, tc := range badReplies {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newScriptedDialog(2, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
				recv <- mustMarshalPacket(t, tc.build(req))
				return nil
			})
			dw, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), d)
			require.NoError(t, err)
			err = dw.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
			require.Error(t, err)
		})
	}
}

func TestAnnouncementRejectedBeforeDecompression(t *testing.T) {
	t.Parallel()

	bomb, ok, err := compress.Compress(make([]byte, (4<<20)+1))
	require.NoError(t, err)
	require.True(t, ok)

	badNotices := []*clipkt.Packet{
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Compress: true, Data: bomb},
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, FragId: 1, FragCount: 2, Data: []byte("hi")},
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Ver: 1, Data: []byte("hi")},
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, DataVersion: 1, Data: []byte("hi")},
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Obj: 72, Data: []byte("hi")},
		{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("bad\x07ctrl")},
	}
	w := sender(17)
	for _, p := range badNotices {
		_, err := w.decode(mustMarshalPacket(t, p))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "decompressed packet too large")
	}
}

func TestInterleavedNoticesDoNotResetExchangeDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noticeWire := mustMarshalPacket(t, &clipkt.Packet{
			Mod:  clientwire.AnnouncementMod,
			Seq:  clientwire.AnnouncementSeq,
			Data: []byte("持续公告"),
		})
		dlg := newScriptedDialog(16, nil)
		w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
			WithExchangeTimeout(100*time.Millisecond),
		)
		require.NoError(t, err)

		done := make(chan error, 1)
		start := time.Now()
		go func() {
			done <- w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
		}()

		// Send notices every 30ms; overall 100ms deadline must still fire at 100ms.
		for range 3 {
			time.Sleep(30 * time.Millisecond)
			dlg.recv <- noticeWire
			synctest.Wait()
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		err = <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 100*time.Millisecond, time.Since(start))
		require.Equal(t, uint32(3), w.NoticeCount.Load())
	})
}

func TestRejectNonPositiveOutboundIndex(t *testing.T) {
	t.Parallel()
	for _, start := range []int32{-1, math.MaxInt32} {
		ss := xnet.NewSession(17, "blue", 0, xnet.WithCSIndex(start))
		dlg := newScriptedDialog(2, nil)
		w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), ss, dlg)
		require.NoError(t, err)
		err = w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
		require.Error(t, err)
		require.Empty(t, dlg.sent)
		require.Zero(t, w.SentMsgCount.Load())
		require.Equal(t, start, ss.CSIndex())
	}
}

func TestSlowCallbackPastDeadlineAlwaysTimesOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		noticeWire := mustMarshalPacket(t, &clipkt.Packet{
			Mod:  clientwire.AnnouncementMod,
			Seq:  clientwire.AnnouncementSeq,
			Data: []byte("慢回调公告"),
		})
		for range 32 {
			var dlg *scriptedDialog
			var replyWire xnet.Pack
			dlg = newScriptedDialog(4, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
				replyWire = mustMarshalPacket(t, &clipkt.Packet{
					Mod:     req.Mod,
					Seq:     req.Seq,
					Index:   req.Index,
					RouteId: req.RouteId,
					Obj:     req.RouteId,
					Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable),
				})
				recv <- noticeWire
				return nil
			})
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(100*time.Millisecond),
				WithNoticeHandler(func(_ Notice) {
					time.Sleep(150 * time.Millisecond)
					dlg.recv <- replyWire
				}),
			)
			require.NoError(t, err)
			err = w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
	})
}

func TestGuildTaskRejectsBusinessInvariantViolations(t *testing.T) {
	t.Parallel()

	p17 := clientwire.GuildParticipant{UID: 17, SID: 1}
	p18 := clientwire.GuildParticipant{UID: 18, SID: 2}
	cases := []struct {
		name string
		task *guildtask.Task
		data []byte
	}{
		{
			name: "create_returns_visitor",
			task: guildtask.NewCreateTask(72, nil),
			data: encodeGuildOK(1, clientwire.GuildRoleVisitor, nil, nil),
		},
		{
			name: "create_returns_other_leader",
			task: guildtask.NewCreateTask(72, nil),
			data: encodeGuildOK(1, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{p18}, nil),
		},
		{
			name: "member_sees_only_self",
			task: guildtask.NewDetailTask(72, nil),
			data: encodeGuildOK(2, clientwire.GuildRoleMember, []clientwire.GuildParticipant{p17}, nil),
		},
		{
			name: "approve_ok_missing_target",
			task: guildtask.NewApproveTask(72, 18, nil),
			data: encodeGuildOK(3, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{p17}, []clientwire.GuildParticipant{p18}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dlg := newScriptedDialog(2, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
				recv <- mustMarshalPacket(t, &clipkt.Packet{
					Mod:     req.Mod,
					Seq:     req.Seq,
					Index:   req.Index,
					RouteId: req.RouteId,
					Obj:     req.RouteId,
					Data:    tc.data,
				})
				return nil
			})
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
			require.NoError(t, err)
			require.Error(t, w.Exchange(t.Context(), tc.task))
		})
	}
}

func TestBoundedNoticeHistoryAndIdleReceive(t *testing.T) {
	t.Parallel()

	var callbackTexts []string
	var legacyPushes int
	dlg := newScriptedDialog(8, nil)
	w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
		WithNoticeLimit(2),
		WithExchangeTimeout(time.Second),
		WithNoticeHandler(func(n Notice) { callbackTexts = append(callbackTexts, n.Text) }),
		WithPushHandler(func(_ *clipkt.Packet) { legacyPushes++ }),
	)
	require.NoError(t, err)

	pushData, err := proto.Marshal(&climsg.SCPushSyncUser{})
	require.NoError(t, err)
	dlg.recv <- mustMarshalPacket(t, &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_PushSyncUser), Data: pushData})
	for _, text := range []string{"n1", "n2", "n3"} {
		dlg.recv <- mustMarshalPacket(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte(text)})
	}

	got1, err := w.ReceiveNotice(t.Context())
	require.NoError(t, err)
	require.Equal(t, "n1", got1.Text)
	require.Equal(t, 1, legacyPushes)

	got2, err := w.ReceiveNotice(t.Context())
	require.NoError(t, err)
	require.Equal(t, "n2", got2.Text)

	got3, err := w.ReceiveNotice(t.Context())
	require.NoError(t, err)
	require.Equal(t, "n3", got3.Text)

	require.Equal(t, []string{"n1", "n2", "n3"}, callbackTexts)
	require.Equal(t, uint32(3), w.NoticeCount.Load())
	// Bounded history retains only the latest 2 notices.
	retained := w.Notices()
	require.Len(t, retained, 2)
	require.Equal(t, "n2", retained[0].Text)
	require.Equal(t, "n3", retained[1].Text)

	// Unexpected non-notice packet during idle ReceiveNotice is rejected and marks desynced.
	dlg.recv <- mustMarshalPacket(t, &clipkt.Packet{
		Mod: clientwire.GuildMod, Seq: clientwire.GuildSeqDetail, Index: 1, RouteId: 72, Obj: 72,
		Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable),
	})
	_, err = w.ReceiveNotice(t.Context())
	require.ErrorIs(t, err, ErrDesynced)
}

type cancelInRouteTask struct {
	task.Taskable
	cancel context.CancelFunc
}

func (t *cancelInRouteTask) RouteID(w core.Worker) (int64, error) {
	id, err := t.Taskable.RouteID(w)
	if err != nil {
		return 0, err
	}
	t.cancel()
	return id, nil
}

func TestCancelBeforeDialogSendDoesNotDesync(t *testing.T) {
	t.Parallel()

	dlg := newScriptedDialog(2, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
		recv <- mustMarshalPacket(t, &clipkt.Packet{
			Mod:     req.Mod,
			Seq:     req.Seq,
			Index:   req.Index,
			RouteId: req.RouteId,
			Obj:     req.RouteId,
			Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeNotFound),
		})
		return nil
	})
	w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	err = w.Exchange(ctx, &cancelInRouteTask{
		Taskable: guildtask.NewDetailTask(72, nil),
		cancel:   cancel,
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrDesynced)
	require.Empty(t, dlg.sent)
	require.Zero(t, w.SentMsgCount.Load())
	require.Zero(t, w.session.CSIndex())

	// Worker remains reusable after pre-send cancellation.
	gt := guildtask.NewDetailTask(72, nil)
	require.NoError(t, w.Exchange(t.Context(), gt))
	reply, ok := gt.Reply()
	require.True(t, ok)
	require.Equal(t, clientwire.GuildCodeNotFound, reply.Code)
	require.Len(t, dlg.sent, 1)
}

func TestDesyncRetainsFirstErrorAndBlocksWorkerReuse(t *testing.T) {
	t.Parallel()

	dlg := newScriptedDialog(4, func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
		recv <- mustMarshalPacket(t, &clipkt.Packet{
			Mod:     req.Mod,
			Seq:     req.Seq,
			Index:   req.Index,
			RouteId: req.RouteId,
			Obj:     req.RouteId,
			Data:    []byte{1, 7}, // invalid business code -> done=true, err!=nil
		})
		return nil
	})
	w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
	require.NoError(t, err)

	firstErr := w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
	require.ErrorIs(t, firstErr, ErrDesynced)
	require.ErrorContains(t, firstErr, "invalid guild reply code=7")

	// Queue a notice that must remain untouched.
	dlg.recv <- mustMarshalPacket(t, &clipkt.Packet{
		Mod:  clientwire.AnnouncementMod,
		Seq:  clientwire.AnnouncementSeq,
		Data: []byte("未吞公告"),
	})

	// Even with canceled ctx or invalid task args, first desync error is retained without touching transport.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	err2 := w.Exchange(canceledCtx, guildtask.NewCreateTask(0, nil))
	require.ErrorIs(t, err2, ErrDesynced)
	require.ErrorContains(t, err2, "invalid guild reply code=7")
	require.NotErrorIs(t, err2, context.Canceled)

	_, err3 := w.ReceiveNotice(t.Context())
	require.ErrorIs(t, err3, ErrDesynced)
	require.ErrorContains(t, err3, "invalid guild reply code=7")

	require.Len(t, dlg.sent, 1)
	require.Len(t, dlg.recv, 1)
}
