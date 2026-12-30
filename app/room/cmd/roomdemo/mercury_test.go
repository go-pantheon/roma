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
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	mercuryclient "github.com/go-pantheon/roma/mercury/client"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"google.golang.org/protobuf/proto"
)

func noticeHexLine(t *testing.T, p *clipkt.Packet) string {
	t.Helper()
	raw, err := proto.Marshal(p)
	if err != nil {
		t.Fatalf("marshal notice packet: %v", err)
	}
	return hex.EncodeToString(raw)
}

func TestMercuryDemoHappyPathAndArgs(t *testing.T) {
	t.Parallel()

	got, err := parseOptions([]string{"--mercury"}, io.Discard)
	if err != nil || !got.mercury || got.roomID != guildDemoID {
		t.Fatalf("parseOptions(--mercury) = (%+v, %v)", got, err)
	}
	for _, bad := range [][]string{
		{"--mercury", "--room", "72"},
		{"--mercury", "--idle"},
		{"--mercury", "--guild"},
		{"--mercury", "--guild-health"},
		{"--mercury=false"},
		{"--mercury", "extra"},
	} {
		if _, err := parseOptions(bad, io.Discard); err == nil {
			t.Fatalf("parseOptions(%v) succeeded, want error", bad)
		}
	}

	n1 := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("全服维护公告 1")})
	n2 := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("全服维护公告 2")})
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"--mercury"}, strings.NewReader(n1+"\n"+n2+"\n"), &stdout, &stderr); err != nil {
		t.Fatalf("run(--mercury) failed: %v (stderr=%q)", err, stderr.String())
	}
	if stdout.String() != "MERCURY_OK\n" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "MERCURY_OK\n")
	}
	if strings.Contains(stderr.String(), "panic:") {
		t.Fatalf("unexpected panic in stderr: %q", stderr.String())
	}
}

func TestMercuryDemoRejectsMalformedStdin(t *testing.T) {
	t.Parallel()

	valid1 := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("公告 A")})
	valid2 := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("公告 B")})
	ctrlNotice := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("公告\n非法")})
	compressedNotice := noticeHexLine(t, &clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Compress: true, Data: []byte("公告 C")})

	cases := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"one_line", valid1 + "\n"},
		{"three_lines", valid1 + "\n" + valid2 + "\n" + valid1 + "\n"},
		{"no_trailing_lf", valid1 + "\n" + valid2},
		{"crlf", valid1 + "\r\n" + valid2 + "\r\n"},
		{"uppercase_hex", strings.ToUpper(valid1) + "\n" + valid2 + "\n"},
		{"odd_hex", valid1 + "a\n" + valid2 + "\n"},
		{"duplicate_notices", valid1 + "\n" + valid1 + "\n"},
		{"control_char_notice", ctrlNotice + "\n" + valid2 + "\n"},
		{"compressed_notice", compressedNotice + "\n" + valid2 + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout bytes.Buffer
			if err := run(t.Context(), []string{"--mercury"}, strings.NewReader(tc.input), &stdout, io.Discard); err == nil {
				t.Fatalf("case %s succeeded, want error", tc.name)
			}
			if strings.Contains(stdout.String(), "MERCURY_OK") {
				t.Fatalf("case %s leaked MERCURY_OK: %q", tc.name, stdout.String())
			}
		})
	}
}

func TestMercuryDemoDesyncAndRecovery(t *testing.T) {
	t.Parallel()

	initProfile()
	noticeRaw, err := proto.Marshal(&clipkt.Packet{
		Mod:  clientwire.AnnouncementMod,
		Seq:  clientwire.AnnouncementSeq,
		Data: []byte("失同步滞留测试公告"),
	})
	if err != nil {
		t.Fatalf("marshal notice: %v", err)
	}
	node := newLocalNode(rand.Text())
	logger := slog.New(slog.DiscardHandler)
	if err := verifyMercuryDesyncAndRecovery(t.Context(), logger, node, noticeRaw); err != nil {
		t.Fatalf("verifyMercuryDesyncAndRecovery failed: %v", err)
	}
}

func TestMercuryTCPDialogLoop(t *testing.T) {
	t.Parallel()

	initProfile()
	n1, err := proto.Marshal(&clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("TCP 维护公告 1")})
	if err != nil {
		t.Fatalf("marshal notice 1: %v", err)
	}
	n2, err := proto.Marshal(&clipkt.Packet{Mod: clientwire.AnnouncementMod, Seq: clientwire.AnnouncementSeq, Data: []byte("TCP 维护公告 2")})
	if err != nil {
		t.Fatalf("marshal notice 2: %v", err)
	}
	pushData, err := proto.Marshal(&climsg.SCPushSyncUser{})
	if err != nil {
		t.Fatalf("marshal legacy push data: %v", err)
	}
	legacyPushWire, err := proto.Marshal(&clipkt.Packet{
		Mod:  int32(climod.ModuleID_User),
		Seq:  int32(cliseq.UserSeq_PushSyncUser),
		Data: pushData,
	})
	if err != nil {
		t.Fatalf("marshal legacy push packet: %v", err)
	}

	node := newLocalNode(rand.Text())
	logger := slog.New(slog.DiscardHandler)
	if err := verifyMercuryTCPDialogLoop(t.Context(), logger, node, [2][]byte{n1, n2}, legacyPushWire); err != nil {
		t.Fatalf("verifyMercuryTCPDialogLoop failed: %v", err)
	}
}

func TestMercuryTCPDialogHandshakeRejected(t *testing.T) {
	t.Parallel()

	initProfile()
	if err := verifyMercuryTCPHandshakeRejected(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("verifyMercuryTCPHandshakeRejected failed: %v", err)
	}
}

func TestMercuryTCPDialogLateHandshakeCanceledBeforeSend(t *testing.T) {
	t.Parallel()

	initProfile()
	node := newLocalNode(rand.Text())
	store := newMemoryGuildStore(guildDemoID, node)
	gr := guild.New(store, node)
	defer func() {
		if err := gr.DrainResult(); err != nil {
			t.Errorf("guild drain failed: %v", err)
		}
	}()

	srv, err := newLoopbackGuildTCPServer(t.Context(), gr)
	if err != nil {
		t.Fatalf("newLoopbackGuildTCPServer: %v", err)
	}
	releaseHandshake := make(chan struct{})
	srv.releaseHandshake = releaseHandshake
	defer func() {
		if err := srv.Close(); err != nil {
			t.Errorf("server close: %v", err)
		}
	}()

	conn, err := dialMercuryTCPClient(t.Context(), srv.Addr(), mercuryLeaderUID, mercuryLeaderSID, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatalf("dialMercuryTCPClient: %v", err)
	}
	defer func() {
		if err := conn.Close(t.Context()); err != nil {
			t.Errorf("conn close: %v", err)
		}
	}()

	// Cancel the first request while handshake is still pending: formal Worker
	// must fail with context error without advancing SentCount or desyncing.
	shortCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if _, err := conn.client.GuildDetail(shortCtx, guildDemoID); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, mercuryclient.ErrDesynced) {
		t.Fatalf("canceled-before-auth GuildDetail err=%v, want DeadlineExceeded without ErrDesynced", err)
	}
	if conn.client.SentCount() != 0 {
		t.Fatalf("SentCount after pre-auth cancel = %d, want 0", conn.client.SentCount())
	}

	// Release handshake ack and verify the next valid request succeeds cleanly.
	close(releaseHandshake)
	got, err := conn.client.GuildDetail(t.Context(), guildDemoID)
	if err != nil {
		t.Fatalf("GuildDetail after late handshake failed: %v", err)
	}
	if got.Code != clientwire.GuildCodeNotFound {
		t.Fatalf("GuildDetail code=%d, want %d", got.Code, clientwire.GuildCodeNotFound)
	}
	if conn.client.SentCount() != 1 {
		t.Fatalf("SentCount after valid GuildDetail = %d, want 1", conn.client.SentCount())
	}
}

func TestMercuryTCPDialogMultiFrameAndParentCancel(t *testing.T) {
	t.Parallel()

	initProfile()
	node := newLocalNode(rand.Text())
	store := newMemoryGuildStore(guildDemoID, node)
	gr := guild.New(store, node)
	defer func() {
		if err := gr.DrainResult(); err != nil {
			t.Errorf("guild drain failed: %v", err)
		}
	}()

	parentCtx, parentCancel := context.WithCancel(t.Context())
	defer parentCancel()

	srv, err := newLoopbackGuildTCPServer(parentCtx, gr)
	if err != nil {
		t.Fatalf("newLoopbackGuildTCPServer: %v", err)
	}
	defer func() {
		if err := srv.Close(); err != nil {
			t.Errorf("server close: %v", err)
		}
	}()

	const burstCount = 16
	wantTexts := make([]string, burstCount)
	burstFrames := make([]xnet.Pack, burstCount)
	for i := range burstCount {
		wantTexts[i] = fmt.Sprintf("TCP 连续公告 #%02d", i+1)
		raw, err := proto.Marshal(&clipkt.Packet{
			Mod:  clientwire.AnnouncementMod,
			Seq:  clientwire.AnnouncementSeq,
			Data: []byte(wantTexts[i]),
		})
		if err != nil {
			t.Fatalf("marshal burst notice %d: %v", i, err)
		}
		burstFrames[i] = raw
	}
	srv.QueueBeforeReply(mercuryLeaderUID, 1, burstFrames...)

	var gotNotices []string
	conn, err := dialMercuryTCPClient(
		parentCtx,
		srv.Addr(),
		mercuryLeaderUID,
		mercuryLeaderSID,
		slog.New(slog.DiscardHandler),
		func(n mercuryclient.Notice) {
			gotNotices = append(gotNotices, n.Text)
		},
		nil,
	)
	if err != nil {
		t.Fatalf("dialMercuryTCPClient: %v", err)
	}

	created, err := conn.client.CreateGuild(parentCtx, guildDemoID)
	if err != nil {
		t.Fatalf("CreateGuild over TCP: %v", err)
	}
	if err := expectGuildOK(created, 1, clientwire.GuildRoleLeader, []int64{mercuryLeaderUID}); err != nil {
		t.Fatalf("CreateGuild reply: %v", err)
	}
	if len(gotNotices) != burstCount {
		t.Fatalf("got %d notices, want %d", len(gotNotices), burstCount)
	}
	for i, want := range wantTexts {
		if gotNotices[i] != want {
			t.Fatalf("notice[%d] = %q, want %q", i, gotNotices[i], want)
		}
	}

	// Cancel parent context while both server and TCP Dialog are idle, then
	// verify clean teardown and Receive() closure without hanging.
	parentCancel()
	stopCtx, stopCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopCancel()
	if err := conn.Close(stopCtx); err != nil {
		t.Fatalf("Close after parent cancel: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("server close: %v", err)
	}
}
