package main

import (
	"bufio"
	"crypto/rand"
	"io"
	"strings"
	"testing"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func startGuildHealthDemo(t *testing.T) *runningDemo {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		done <- run(t.Context(), []string{"--guild-health"}, stdinR, stdoutW, io.Discard)
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		_ = stdoutR.Close()
	})
	br := bufio.NewReader(stdoutR)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read guild-health READY: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "READY" || !strings.HasPrefix(fields[1], "127.0.0.1:") || fields[2] == "" {
		t.Fatalf("invalid guild-health READY line: %q", line)
	}
	return &runningDemo{addr: fields[1], bootID: fields[2], stdinW: stdinW, stdoutR: br, done: done}
}

func readControlLine(t *testing.T, br *bufio.Reader, want string) {
	t.Helper()
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := br.ReadString('\n')
		ch <- res{line: line, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read %s failed: %v", want, r.err)
		}
		if r.line != want+"\n" {
			t.Fatalf("got control line %q, want %q", r.line, want+"\n")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", want)
	}
}

func TestGuildHealthDemoDegradeIsolateAndRecover(t *testing.T) {
	t.Parallel()
	d := startGuildHealthDemo(t)

	// Keep both Room 72 and Guild 72 bindings open across degradation and recovery.
	roomCli := newDemoClient(t, d.addr, guildDemoID)
	roomCli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})

	guildCli := newGuildDemoClient(t, d.addr)
	if r := guildCli.call(17, 1, guildSeqCreate, []byte{1}); r.code != 0 || r.version != 1 || r.role != 1 {
		t.Fatalf("create guild 72 = %+v, want ok v1 leader", r)
	}

	// Switch DB probe stub down and wait for formal probe + /guild-readyz=503 convergence.
	if _, err := io.WriteString(d.stdinW, "PROBE_DOWN\n"); err != nil {
		t.Fatalf("write PROBE_DOWN: %v", err)
	}
	readControlLine(t, d.stdoutR, "DEGRADED")

	// Existing guild stream detail returns code=5 while keeping stream open.
	if r := guildCli.call(17, 1, guildSeqDetail, []byte{1}); r.code != 5 {
		t.Fatalf("degraded existing stream detail = %+v, want code=5", r)
	}

	// New Bind create (another guild ID 73 and new session bind on guild 72) returns exact FailedPrecondition.
	for _, tc := range []struct {
		oid int64
		op  int32
	}{{73, guildSeqCreate}, {guildDemoID, guildSeqDetail}} {
		s, err := guildCli.open(18, 2, tc.oid, demoColor)
		if err != nil {
			t.Fatalf("open degraded bind stream oid=%d: %v", tc.oid, err)
		}
		if err := s.Send(&intra.TunnelRequest{
			Mod:      guildModID,
			Seq:      tc.op,
			Obj:      tc.oid,
			Envelope: &binding.Envelope{Bind: true, Uid: 18, Session: rand.Text()},
		}); err != nil {
			t.Fatalf("send degraded bind oid=%d: %v", tc.oid, err)
		}
		_, err = s.Recv()
		if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "guild dependency unavailable" {
			t.Fatalf("degraded bind oid=%d err=%v, want FailedPrecondition 'guild dependency unavailable'", tc.oid, err)
		}
	}

	// Existing Room 72 stream continues succeeding while guild is degraded.
	var detail msg.SCRoomDetail
	roomCli.call(17, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: guildDemoID}, &detail)
	if detail.GetRoom().GetBasic().GetId() != guildDemoID {
		t.Fatalf("degraded room detail room_id=%d, want %d", detail.GetRoom().GetBasic().GetId(), guildDemoID)
	}

	// Switch DB probe stub up and wait for formal probe + /guild-readyz=200 convergence.
	if _, err := io.WriteString(d.stdinW, "PROBE_UP\n"); err != nil {
		t.Fatalf("write PROBE_UP: %v", err)
	}
	readControlLine(t, d.stdoutR, "RECOVERED")

	// Existing guild stream detail succeeds with original v1 snapshot.
	if r := guildCli.call(17, 1, guildSeqDetail, []byte{1}); r.code != 0 || r.version != 1 || r.role != 1 {
		t.Fatalf("recovered guild detail = %+v, want ok v1 leader", r)
	}

	guildCli.closeStreams()
	roomCli.closeStreams()

	rest, err := d.stopAndRead(t)
	if err != nil {
		t.Fatalf("guild-health shutdown failed: %v", err)
	}
	if rest != "GUILD_ROOM_OK\n" {
		t.Fatalf("final stdout = %q, want %q", rest, "GUILD_ROOM_OK\n")
	}
}

func TestGuildHealthDemoNegativeControls(t *testing.T) {
	t.Parallel()

	t.Run("flag_conflicts", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{
			{"--guild-health", "--guild"},
			{"--guild-health", "--room", "72"},
			{"--guild-health", "--idle"},
			{"--guild-health", "extra"},
			{"--guild-health=false"},
		} {
			if _, err := parseOptions(args, io.Discard); err == nil {
				t.Fatalf("expected parseOptions(%v) to fail", args)
			}
		}
	})

	t.Run("premature_eof", func(t *testing.T) {
		t.Parallel()
		d := startGuildHealthDemo(t)
		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected error on premature EOF")
		}
		if rest != "" {
			t.Fatalf("expected no GUILD_ROOM_OK on premature EOF, got %q", rest)
		}
	})

	t.Run("out_of_order_probe_up", func(t *testing.T) {
		t.Parallel()
		d := startGuildHealthDemo(t)
		_, _ = io.WriteString(d.stdinW, "PROBE_UP\n")
		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected error on out-of-order PROBE_UP")
		}
		if strings.Contains(rest, "GUILD_ROOM_OK") {
			t.Fatalf("must not emit GUILD_ROOM_OK on bad order: %q", rest)
		}
	})

	t.Run("unknown_command", func(t *testing.T) {
		t.Parallel()
		d := startGuildHealthDemo(t)
		_, _ = io.WriteString(d.stdinW, "UNKNOWN\n")
		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected error on unknown control command")
		}
		if strings.Contains(rest, "GUILD_ROOM_OK") {
			t.Fatalf("must not emit GUILD_ROOM_OK on unknown command: %q", rest)
		}
	})
}
