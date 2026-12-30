package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	mercuryclient "github.com/go-pantheon/roma/mercury/client"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/go-pantheon/roma/pkg/ownership"
	"google.golang.org/protobuf/proto"
)

const (
	mercuryLeaderUID    int64 = 17
	mercuryLeaderSID    int64 = 1
	mercuryApplicantUID int64 = 18
	mercuryApplicantSID int64 = 2
	mercuryMaxStdinSize       = 16 << 10
)

func readMercuryNoticePackets(r io.Reader) ([2][]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, mercuryMaxStdinSize+1))
	if err != nil {
		return [2][]byte{}, fmt.Errorf("read mercury stdin: %w", err)
	}
	if len(raw) > mercuryMaxStdinSize {
		return [2][]byte{}, errors.New("mercury stdin exceeds size limit")
	}
	if len(raw) == 0 || bytes.ContainsRune(raw, '\r') || raw[len(raw)-1] != '\n' {
		return [2][]byte{}, errors.New("mercury stdin must contain two LF-terminated lowercase hex notice packets")
	}
	lines := strings.Split(string(raw[:len(raw)-1]), "\n")
	if len(lines) != 2 {
		return [2][]byte{}, fmt.Errorf("mercury stdin requires exactly 2 notice lines, got %d", len(lines))
	}
	var out [2][]byte
	for i, line := range lines {
		if !isLowerEvenHex(line) {
			return [2][]byte{}, fmt.Errorf("notice line %d is not lowercase even hex", i+1)
		}
		decoded, err := hex.DecodeString(line)
		if err != nil {
			return [2][]byte{}, fmt.Errorf("decode notice line %d: %w", i+1, err)
		}
		out[i] = decoded
	}
	if bytes.Equal(out[0], out[1]) {
		return [2][]byte{}, errors.New("mercury stdin notices must be distinct")
	}
	return out, nil
}

func isLowerEvenHex(s string) bool {
	if len(s) == 0 || len(s)%2 != 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// guildPacketSession forwards decoded client packets directly onto a real
// in-process guild.Runtime without duplicating guild business logic.
type guildPacketSession struct {
	rt      *guild.Runtime
	uid     int64
	sid     int64
	mu      sync.Mutex
	binding *guild.Binding
	boundID int64
}

func (s *guildPacketSession) execute(ctx context.Context, req *clipkt.Packet) ([]byte, error) {
	s.mu.Lock()
	b := s.binding
	boundID := s.boundID
	s.mu.Unlock()

	if b == nil || boundID != req.RouteId || !b.Valid() {
		if b != nil {
			b.Close()
		}
		var err error
		b, err = s.rt.Bind(ctx, req.RouteId, s.uid, s.sid, req.Seq == guild.SeqCreate)
		if err != nil {
			if errors.Is(err, ownership.ErrMissing) {
				return clientwire.EncodeGuildErrorReply(clientwire.GuildCodeNotFound), nil
			}
			if errors.Is(err, guild.ErrDependencyUnavailable) {
				return clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable), nil
			}
			return nil, err
		}
		s.mu.Lock()
		s.binding = b
		s.boundID = req.RouteId
		s.mu.Unlock()
	}

	return b.Execute(ctx, req.Seq, req.Data)
}

func (s *guildPacketSession) close() {
	s.mu.Lock()
	b := s.binding
	s.binding = nil
	s.boundID = 0
	s.mu.Unlock()
	if b != nil {
		b.Close()
	}
}

func marshalGuildReplyPacket(req *clipkt.Packet, data []byte) ([]byte, error) {
	return proto.Marshal(&clipkt.Packet{
		Mod:     req.Mod,
		Seq:     req.Seq,
		Index:   req.Index,
		RouteId: req.RouteId,
		Obj:     req.RouteId,
		Data:    data,
	})
}

// runtimeGuildDialog bridges a formal Mercury Client directly onto a real
// in-process guild.Runtime without implementing guild business rules or
// client-side packet demuxing.
type runtimeGuildDialog struct {
	xnet.ClientDialog

	ctx            context.Context
	session        guildPacketSession
	recv           chan xnet.Pack
	mu             sync.Mutex
	inject         map[int][]xnet.Pack
	dropReplyCalls map[int]bool
	sendSeq        int
}

func newRuntimeGuildDialog(ctx context.Context, rt *guild.Runtime, uid, sid int64) *runtimeGuildDialog {
	return &runtimeGuildDialog{
		ctx: ctx,
		session: guildPacketSession{
			rt:  rt,
			uid: uid,
			sid: sid,
		},
		recv:           make(chan xnet.Pack, 16),
		inject:         make(map[int][]xnet.Pack),
		dropReplyCalls: make(map[int]bool),
	}
}

func (d *runtimeGuildDialog) queueInjectOnCall(callNum int, frames ...xnet.Pack) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inject[callNum] = append(d.inject[callNum], frames...)
}

func (d *runtimeGuildDialog) dropReplyOnCall(callNum int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dropReplyCalls[callNum] = true
}

func (d *runtimeGuildDialog) sendCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sendSeq
}

func (d *runtimeGuildDialog) Send(raw xnet.Pack) error {
	req := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, req); err != nil {
		return err
	}

	d.mu.Lock()
	d.sendSeq++
	callNum := d.sendSeq
	injected := d.inject[callNum]
	delete(d.inject, callNum)
	dropReply := d.dropReplyCalls[callNum]
	delete(d.dropReplyCalls, callNum)
	d.mu.Unlock()

	for _, frame := range injected {
		d.recv <- frame
	}

	replyData, err := d.session.execute(d.ctx, req)
	if err != nil {
		return err
	}
	if dropReply {
		return nil
	}
	wire, err := marshalGuildReplyPacket(req, replyData)
	if err != nil {
		return err
	}
	d.recv <- wire
	return nil
}

func (d *runtimeGuildDialog) Receive() <-chan xnet.Pack {
	return d.recv
}

func (d *runtimeGuildDialog) CloseBinding() {
	d.session.close()
}

func runMercuryDemo(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	initProfile()
	noticeFrames, err := readMercuryNoticePackets(stdin)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	node := newLocalNode(rand.Text())
	guildStore := newMemoryGuildStore(guildDemoID, node)
	gr := guild.New(guildStore, node)

	leaderDlg := newRuntimeGuildDialog(ctx, gr, mercuryLeaderUID, mercuryLeaderSID)
	applicantDlg := newRuntimeGuildDialog(ctx, gr, mercuryApplicantUID, mercuryApplicantSID)
	defer leaderDlg.CloseBinding()
	defer applicantDlg.CloseBinding()

	legacyPushData, err := proto.Marshal(&climsg.SCPushSyncUser{})
	if err != nil {
		return err
	}
	legacyPushWire, err := proto.Marshal(&clipkt.Packet{
		Mod:  int32(climod.ModuleID_User),
		Seq:  int32(cliseq.UserSeq_PushSyncUser),
		Data: legacyPushData,
	})
	if err != nil {
		return err
	}
	// Interleave the two authoritative notice packets and a legacy 1..6 push
	// during the leader's CreateGuild exchange, and both notices during ApplyGuild.
	leaderDlg.queueInjectOnCall(1, noticeFrames[0], legacyPushWire, noticeFrames[1])
	applicantDlg.queueInjectOnCall(2, noticeFrames[0], noticeFrames[1])

	var leaderNotices []string
	var leaderLegacyPushes int
	leaderCli, err := mercuryclient.New(mercuryclient.Config{
		UID:             mercuryLeaderUID,
		Logger:          logger,
		Session:         xnet.DefaultSession(),
		Dialog:          leaderDlg,
		ExchangeTimeout: 5 * time.Second,
		OnNotice: func(n mercuryclient.Notice) {
			leaderNotices = append(leaderNotices, n.Text)
		},
		OnPush: func(p *clipkt.Packet) {
			if p.Mod == int32(climod.ModuleID_User) && p.Seq == int32(cliseq.UserSeq_PushSyncUser) {
				leaderLegacyPushes++
			}
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = leaderCli.Stop(context.Background()) }()

	var applicantNotices []string
	applicantCli, err := mercuryclient.New(mercuryclient.Config{
		UID:             mercuryApplicantUID,
		Logger:          logger,
		Session:         xnet.DefaultSession(),
		Dialog:          applicantDlg,
		ExchangeTimeout: 5 * time.Second,
		OnNotice: func(n mercuryclient.Notice) {
			applicantNotices = append(applicantNotices, n.Text)
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = applicantCli.Stop(context.Background()) }()

	if err := runMercuryGuildScenario(ctx, leaderCli, applicantCli, &leaderNotices, &applicantNotices, &leaderLegacyPushes); err != nil {
		_ = gr.DrainResult()
		return err
	}

	// Verify explicit idle notice reception with no pending request.
	leaderDlg.recv <- noticeFrames[0]
	idleNotice, err := leaderCli.ReceiveNotice(ctx)
	if err != nil {
		_ = gr.DrainResult()
		return fmt.Errorf("leader idle receive notice: %w", err)
	}
	if idleNotice.Text != leaderNotices[0] {
		_ = gr.DrainResult()
		return fmt.Errorf("idle notice mismatch: got %q want %q", idleNotice.Text, leaderNotices[0])
	}

	if err := verifyMercuryNegativeClientRules(ctx, logger); err != nil {
		_ = gr.DrainResult()
		return err
	}
	if err := verifyMercuryDesyncAndRecovery(ctx, logger, node, noticeFrames[0]); err != nil {
		_ = gr.DrainResult()
		return err
	}
	if err := verifyMercuryTCPDialogLoop(ctx, logger, node, noticeFrames, legacyPushWire); err != nil {
		_ = gr.DrainResult()
		return err
	}

	leaderDlg.CloseBinding()
	applicantDlg.CloseBinding()
	if err := gr.DrainResult(); err != nil {
		return fmt.Errorf("mercury guild drain failed: %w", err)
	}
	snap, err := guildStore.Load(guildDemoID)
	if err != nil {
		return fmt.Errorf("mercury guild snapshot missing: %w", err)
	}
	if snap.Version != 3 || guildStore.Held() {
		return fmt.Errorf("unexpected mercury guild snapshot: version=%d held=%t", snap.Version, guildStore.Held())
	}

	_, err = fmt.Fprintln(stdout, "MERCURY_OK")
	return err
}

func runMercuryGuildScenario(
	ctx context.Context,
	leaderCli, applicantCli *mercuryclient.Client,
	leaderNotices, applicantNotices *[]string,
	leaderLegacyPushes *int,
) error {
	if err := verifyMercuryCreateAndApply(ctx, leaderCli, applicantCli, leaderNotices, applicantNotices, leaderLegacyPushes); err != nil {
		return err
	}
	return verifyMercuryApproveAndDetail(ctx, leaderCli, applicantCli)
}

func verifyMercuryCreateAndApply(
	ctx context.Context,
	leaderCli, applicantCli *mercuryclient.Client,
	leaderNotices, applicantNotices *[]string,
	leaderLegacyPushes *int,
) error {
	// 1. Non-create detail before guild exists returns NotFound(4).
	missing, err := applicantCli.GuildDetail(ctx, guildDemoID)
	if err != nil {
		return fmt.Errorf("applicant detail before create: %w", err)
	}
	if missing.Code != clientwire.GuildCodeNotFound {
		return fmt.Errorf("detail before create code=%d, want %d", missing.Code, clientwire.GuildCodeNotFound)
	}

	// 2. Leader (UID 17 != guildID 72) creates guild while receiving two notices + legacy push.
	created, err := leaderCli.CreateGuild(ctx, guildDemoID)
	if err != nil {
		return fmt.Errorf("leader create guild: %w", err)
	}
	if err := expectGuildOK(created, 1, clientwire.GuildRoleLeader, []int64{mercuryLeaderUID}); err != nil {
		return fmt.Errorf("create reply: %w", err)
	}
	if len(*leaderNotices) != 2 || (*leaderNotices)[0] == (*leaderNotices)[1] || *leaderLegacyPushes != 1 {
		return fmt.Errorf("unexpected leader notice/push delivery: notices=%q legacyPushes=%d", *leaderNotices, *leaderLegacyPushes)
	}
	storedLeaderNotices := leaderCli.Notices()
	if len(storedLeaderNotices) != 2 || storedLeaderNotices[0].Text != (*leaderNotices)[0] || storedLeaderNotices[1].Text != (*leaderNotices)[1] {
		return errors.New("leader notice buffer order mismatch")
	}

	// 3. Applicant (UID 18 != guildID 72) applies while receiving both notices in order.
	applied, err := applicantCli.ApplyGuild(ctx, guildDemoID)
	if err != nil {
		return fmt.Errorf("applicant apply guild: %w", err)
	}
	if err := expectGuildOK(applied, 2, clientwire.GuildRoleApplicant, nil); err != nil {
		return fmt.Errorf("apply reply: %w", err)
	}
	if len(*applicantNotices) != 2 || (*applicantNotices)[0] != (*leaderNotices)[0] || (*applicantNotices)[1] != (*leaderNotices)[1] {
		return fmt.Errorf("applicant notice order mismatch: got=%q want=%q", *applicantNotices, *leaderNotices)
	}
	return nil
}

func verifyMercuryApproveAndDetail(ctx context.Context, leaderCli, applicantCli *mercuryclient.Client) error {
	// 4. Non-leader approve returns Forbidden(1); leader approve admits UID 18.
	forbidden, err := applicantCli.ApproveGuild(ctx, guildDemoID, mercuryApplicantUID)
	if err != nil {
		return fmt.Errorf("applicant forbidden approve: %w", err)
	}
	if forbidden.Code != clientwire.GuildCodeForbidden {
		return fmt.Errorf("non-leader approve code=%d, want %d", forbidden.Code, clientwire.GuildCodeForbidden)
	}
	approved, err := leaderCli.ApproveGuild(ctx, guildDemoID, mercuryApplicantUID)
	if err != nil {
		return fmt.Errorf("leader approve guild: %w", err)
	}
	wantMembers := []int64{mercuryLeaderUID, mercuryApplicantUID}
	if err := expectGuildOK(approved, 3, clientwire.GuildRoleLeader, wantMembers); err != nil {
		return fmt.Errorf("approve reply: %w", err)
	}

	// 5. Both leader and member read detail and confirm role/visibility.
	leaderDetail, err := leaderCli.GuildDetail(ctx, guildDemoID)
	if err != nil {
		return fmt.Errorf("leader detail: %w", err)
	}
	if err := expectGuildOK(leaderDetail, 3, clientwire.GuildRoleLeader, wantMembers); err != nil {
		return fmt.Errorf("leader detail: %w", err)
	}
	memberDetail, err := applicantCli.GuildDetail(ctx, guildDemoID)
	if err != nil {
		return fmt.Errorf("member detail: %w", err)
	}
	if err := expectGuildOK(memberDetail, 3, clientwire.GuildRoleMember, wantMembers); err != nil {
		return fmt.Errorf("member detail: %w", err)
	}
	return nil
}

func expectGuildOK(got mercuryclient.GuildReply, version int64, role byte, memberUIDs []int64) error {
	if got.Code != clientwire.GuildCodeOK || got.Version != version || got.Role != role {
		return fmt.Errorf("unexpected header: %+v", got)
	}
	if len(got.Members) != len(memberUIDs) || len(got.Applicants) != 0 {
		return fmt.Errorf("unexpected counts: members=%d applicants=%d", len(got.Members), len(got.Applicants))
	}
	for i, uid := range memberUIDs {
		if got.Members[i].UID != uid {
			return fmt.Errorf("member[%d] uid=%d want %d", i, got.Members[i].UID, uid)
		}
	}
	return nil
}

type negativeDialog struct {
	xnet.ClientDialog
	recv   chan xnet.Pack
	onSend func(*clipkt.Packet, chan<- xnet.Pack) error
}

func (d *negativeDialog) Send(raw xnet.Pack) error {
	req := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, req); err != nil {
		return err
	}
	if d.onSend != nil {
		return d.onSend(req, d.recv)
	}
	return nil
}

func (d *negativeDialog) Receive() <-chan xnet.Pack { return d.recv }

func verifyMercuryNegativeClientRules(ctx context.Context, logger *slog.Logger) error {
	// Zero guild ID must be rejected without defaulting to UID.
	zeroDlg := &negativeDialog{recv: make(chan xnet.Pack, 1)}
	zeroCli, err := mercuryclient.New(mercuryclient.Config{UID: mercuryLeaderUID, Logger: logger, Dialog: zeroDlg})
	if err != nil {
		return err
	}
	if _, err := zeroCli.CreateGuild(ctx, 0); err == nil {
		return errors.New("expected error for zero guild ID")
	}

	cases := []struct {
		name  string
		reply func(req *clipkt.Packet) *clipkt.Packet
	}{
		{
			name: "wrong_index",
			reply: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index + 1, RouteId: req.RouteId, Obj: req.RouteId, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "wrong_obj",
			reply: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: req.RouteId, Obj: req.RouteId + 1, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "wrong_conn_id",
			reply: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, ConnId: req.ConnId + 1, RouteId: req.RouteId, Obj: req.RouteId, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "nonzero_ver",
			reply: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Ver: 1, Index: req.Index, RouteId: req.RouteId, Obj: req.RouteId, Data: clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable)}
			},
		},
		{
			name: "control_char_notice",
			reply: func(_ *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("bad\nnotice")}
			},
		},
		{
			name: "invalid_guild_code",
			reply: func(req *clipkt.Packet) *clipkt.Packet {
				return &clipkt.Packet{Mod: req.Mod, Seq: req.Seq, Index: req.Index, RouteId: req.RouteId, Obj: req.RouteId, Data: []byte{1, 7}}
			},
		},
	}
	for _, tc := range cases {
		dlg := &negativeDialog{
			recv: make(chan xnet.Pack, 1),
			onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
				wire, err := proto.Marshal(tc.reply(req))
				if err != nil {
					return err
				}
				recv <- wire
				return nil
			},
		}
		cli, err := mercuryclient.New(mercuryclient.Config{UID: mercuryLeaderUID, Logger: logger, Dialog: dlg, ExchangeTimeout: 2 * time.Second})
		if err != nil {
			return err
		}
		if _, err := cli.GuildDetail(ctx, guildDemoID); err == nil {
			return fmt.Errorf("negative case %s unexpectedly succeeded", tc.name)
		}
	}
	return nil
}

// verifyMercuryDesyncAndRecovery proves on a real guild.Runtime that a write
// which succeeds server-side but loses its wire reply marks the old Client
// desynced (blocking all further sends/reads without consuming buffered frames)
// and recovers via a new connection + new Client read-only GuildDetail query
// without duplicating the write.
func verifyMercuryDesyncAndRecovery(ctx context.Context, logger *slog.Logger, node ownership.Node, staleNotice xnet.Pack) error {
	store := newMemoryGuildStore(guildDemoID, node)
	rt := guild.New(store, node)

	staleDlg := newRuntimeGuildDialog(ctx, rt, mercuryLeaderUID, mercuryLeaderSID)
	defer staleDlg.CloseBinding()
	staleCli, err := mercuryclient.New(mercuryclient.Config{
		UID:             mercuryLeaderUID,
		Logger:          logger,
		Session:         xnet.DefaultSession(),
		Dialog:          staleDlg,
		ExchangeTimeout: 40 * time.Millisecond,
	})
	if err != nil {
		return err
	}
	defer func() { _ = staleCli.Stop(context.Background()) }()

	// Pre-send validation, pre-send cancel, and idle ReceiveNotice timeout must not desync.
	if _, err := staleCli.CreateGuild(ctx, 0); err == nil || errors.Is(err, mercuryclient.ErrDesynced) {
		return fmt.Errorf("pre-send invalid guild ID unexpected err=%w", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := staleCli.CreateGuild(canceledCtx, guildDemoID); !errors.Is(err, context.Canceled) || errors.Is(err, mercuryclient.ErrDesynced) {
		return fmt.Errorf("pre-send canceled unexpected err=%w", err)
	}
	if _, err := staleCli.ReceiveNotice(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, mercuryclient.ErrDesynced) {
		return fmt.Errorf("idle receive notice timeout unexpected err=%w", err)
	}
	if staleDlg.sendCount() != 0 {
		return fmt.Errorf("pre-send controls sent %d frames, want 0", staleDlg.sendCount())
	}

	// Execute a real CreateGuild write on guild.Runtime, but drop its wire reply.
	staleDlg.dropReplyOnCall(1)
	if _, err := staleCli.CreateGuild(ctx, guildDemoID); !errors.Is(err, mercuryclient.ErrDesynced) || !errors.Is(err, context.DeadlineExceeded) {
		_ = rt.DrainResult()
		return fmt.Errorf("lost-reply create unexpected err=%w", err)
	}
	if saves := len(store.Audit().Saves); saves != 1 {
		_ = rt.DrainResult()
		return fmt.Errorf("expected 1 persisted save after lost-reply create, got %d", saves)
	}

	// Buffer a frame on the stale transport and verify all public operations reject
	// without touching the transport or swallowing the buffered frame.
	staleDlg.recv <- staleNotice
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"create", func() error { _, err := staleCli.CreateGuild(ctx, guildDemoID); return err }},
		{"apply", func() error { _, err := staleCli.ApplyGuild(ctx, guildDemoID); return err }},
		{"approve", func() error { _, err := staleCli.ApproveGuild(ctx, guildDemoID, mercuryApplicantUID); return err }},
		{"detail", func() error { _, err := staleCli.GuildDetail(ctx, guildDemoID); return err }},
		{"receive_notice", func() error { _, err := staleCli.ReceiveNotice(ctx); return err }},
	} {
		err := tc.call()
		if !errors.Is(err, mercuryclient.ErrDesynced) || !errors.Is(err, context.DeadlineExceeded) {
			_ = rt.DrainResult()
			return fmt.Errorf("desynced %s unexpected err=%w", tc.name, err)
		}
	}
	if staleDlg.sendCount() != 1 || staleCli.SentCount() != 1 || len(staleDlg.recv) != 1 {
		_ = rt.DrainResult()
		return fmt.Errorf("desynced client touched transport: dialogSends=%d clientSends=%d buffered=%d", staleDlg.sendCount(), staleCli.SentCount(), len(staleDlg.recv))
	}
	if saves := len(store.Audit().Saves); saves != 1 {
		_ = rt.DrainResult()
		return fmt.Errorf("desynced calls mutated store: saves=%d", saves)
	}

	_ = staleCli.Stop(context.Background())
	staleDlg.CloseBinding()

	// Recover via a brand-new connection and Client by querying the original guild ID read-only.
	freshDlg := newRuntimeGuildDialog(ctx, rt, mercuryLeaderUID, mercuryLeaderSID)
	defer freshDlg.CloseBinding()
	freshCli, err := mercuryclient.New(mercuryclient.Config{
		UID:             mercuryLeaderUID,
		Logger:          logger,
		Session:         xnet.DefaultSession(),
		Dialog:          freshDlg,
		ExchangeTimeout: 5 * time.Second,
	})
	if err != nil {
		_ = rt.DrainResult()
		return err
	}
	defer func() { _ = freshCli.Stop(context.Background()) }()

	recovered, err := freshCli.GuildDetail(ctx, guildDemoID)
	if err != nil {
		_ = rt.DrainResult()
		return fmt.Errorf("recovery guild detail failed: %w", err)
	}
	if err := expectGuildOK(recovered, 1, clientwire.GuildRoleLeader, []int64{mercuryLeaderUID}); err != nil {
		_ = rt.DrainResult()
		return fmt.Errorf("recovery guild detail reply: %w", err)
	}
	if saves := len(store.Audit().Saves); saves != 1 || freshDlg.sendCount() != 1 {
		_ = rt.DrainResult()
		return fmt.Errorf("unexpected recovery audit: saves=%d freshSends=%d", saves, freshDlg.sendCount())
	}

	_ = freshCli.Stop(context.Background())
	freshDlg.CloseBinding()
	if err := rt.DrainResult(); err != nil {
		return fmt.Errorf("recovery runtime drain failed: %w", err)
	}
	snap, err := store.Load(guildDemoID)
	if err != nil || snap.Version != 1 || store.Held() {
		return fmt.Errorf("unexpected recovery snapshot: version=%d held=%t err=%w", snap.Version, store.Held(), err)
	}
	return nil
}
