package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"strings"
	"testing"

	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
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
