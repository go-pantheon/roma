package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	guildModID      int32 = 8
	guildSeqCreate  int32 = 101
	guildSeqApply   int32 = 102
	guildSeqApprove int32 = 103
	guildSeqDetail  int32 = 104
)

type guildReply struct {
	code       byte
	version    int64
	role       byte
	members    []testGuildMember
	applicants []testGuildMember
}

func decodeGuildReply(t *testing.T, data []byte) guildReply {
	t.Helper()
	if len(data) < 2 || data[0] != 1 {
		t.Fatalf("invalid guild reply header: %x", data)
	}
	r := guildReply{code: data[1]}
	if r.code != 0 {
		if len(data) != 2 {
			t.Fatalf("non-zero guild reply must be 2 bytes, got %d (%x)", len(data), data)
		}
		return r
	}
	if len(data) < 12 {
		t.Fatalf("truncated ok guild reply: %x", data)
	}
	r.version = int64(binary.BigEndian.Uint64(data[2:10]))
	r.role = data[10]
	nMembers := int(data[11])
	pos := 12
	if len(data) < pos+nMembers*16+1 {
		t.Fatalf("truncated guild members: %x", data)
	}
	r.members = make([]testGuildMember, nMembers)
	for i := range nMembers {
		r.members[i] = testGuildMember{
			UID: int64(binary.BigEndian.Uint64(data[pos : pos+8])),
			SID: int64(binary.BigEndian.Uint64(data[pos+8 : pos+16])),
		}
		pos += 16
	}
	nApps := int(data[pos])
	pos++
	if len(data) != pos+nApps*16 {
		t.Fatalf("guild reply length mismatch: len=%d want=%d (%x)", len(data), pos+nApps*16, data)
	}
	r.applicants = make([]testGuildMember, nApps)
	for i := range nApps {
		r.applicants[i] = testGuildMember{
			UID: int64(binary.BigEndian.Uint64(data[pos : pos+8])),
			SID: int64(binary.BigEndian.Uint64(data[pos+8 : pos+16])),
		}
		pos += 16
	}
	return r
}

func guildApproveData(targetUID int64) []byte {
	buf := make([]byte, 9)
	buf[0] = 1
	binary.BigEndian.PutUint64(buf[1:9], uint64(targetUID))
	return buf
}

func startGuildDemo(t *testing.T, node *localNode, repo *memoryDirectory, guildStore *memoryGuildStore) *runningDemo {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		if node != nil && repo != nil && guildStore != nil {
			done <- serveGuild(t.Context(), options{roomID: guildDemoID, guild: true}, node, repo, guildStore, stdinR, stdoutW, io.Discard)
			return
		}
		done <- run(t.Context(), []string{"--guild"}, stdinR, stdoutW, io.Discard)
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		_ = stdoutR.Close()
	})
	br := bufio.NewReader(stdoutR)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read guild READY: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "READY" || !strings.HasPrefix(fields[1], "127.0.0.1:") || fields[2] == "" {
		t.Fatalf("invalid guild READY line: %q", line)
	}
	return &runningDemo{addr: fields[1], bootID: fields[2], stdinW: stdinW, stdoutR: br, done: done}
}

func (d *runningDemo) readGuildIdle(t *testing.T) int64 {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := d.stdoutR.ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read GUILD_IDLE: %v", res.err)
		}
		fields := strings.Fields(res.line)
		if len(fields) != 2 || fields[0] != "GUILD_IDLE" || !strings.HasSuffix(res.line, "\n") {
			t.Fatalf("invalid GUILD_IDLE line: %q", res.line)
		}
		ver, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || ver < 0 {
			t.Fatalf("invalid GUILD_IDLE version %q (err=%v)", fields[1], err)
		}
		return ver
	case <-time.After(idleTestTimeout):
		t.Fatal("timed out waiting for GUILD_IDLE line")
		return 0
	}
}

type guildDemoClient struct {
	t         *testing.T
	cc        *grpc.ClientConn
	client    intra.TunnelServiceClient
	guildID   int64
	wantEpoch int64
	streams   map[int64]intra.TunnelService_TunnelClient
	bounds    map[int64]*binding.Envelope
	index     int32
}

func newGuildDemoClient(t *testing.T, addr string) *guildDemoClient {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return &guildDemoClient{
		t:         t,
		cc:        cc,
		client:    intra.NewTunnelServiceClient(cc),
		guildID:   guildDemoID,
		wantEpoch: 1,
		streams:   make(map[int64]intra.TunnelService_TunnelClient),
		bounds:    make(map[int64]*binding.Envelope),
	}
}

func (c *guildDemoClient) open(uid, sid, oid int64, color string) (intra.TunnelService_TunnelClient, error) {
	md := metadata.Pairs(
		xcontext.CtxUID, strconv.FormatInt(uid, 10),
		xcontext.CtxSID, strconv.FormatInt(sid, 10),
		xcontext.CtxOID, strconv.FormatInt(oid, 10),
		xcontext.CtxStatus, "1",
		xcontext.CtxColor, color,
	)
	return c.client.Tunnel(metadata.NewOutgoingContext(c.t.Context(), md))
}

func (c *guildDemoClient) call(uid, sid int64, op int32, payload []byte) guildReply {
	c.t.Helper()
	stream := c.streams[uid]
	if stream == nil {
		var err error
		stream, err = c.open(uid, sid, c.guildID, demoColor)
		if err != nil {
			c.t.Fatalf("open guild stream uid=%d: %v", uid, err)
		}
		c.streams[uid] = stream
	}
	bound := c.bounds[uid]
	if bound == nil {
		e := &binding.Envelope{Bind: true, Uid: uid, Session: rand.Text()}
		if err := stream.Send(&intra.TunnelRequest{Mod: guildModID, Seq: op, Obj: c.guildID, Envelope: e}); err != nil {
			c.t.Fatalf("send guild bind uid=%d: %v", uid, err)
		}
		ack, err := stream.Recv()
		if err != nil {
			c.t.Fatalf("recv guild bind uid=%d: %v", uid, err)
		}
		bound = ack.GetEnvelope()
		if ack.Obj != c.guildID || !bound.GetBind() || bound.Uid != uid || bound.Epoch != c.wantEpoch || bound.BootId == "" || bound.ActivationId == "" {
			c.t.Fatalf("invalid guild bind ack: %v", ack)
		}
		c.bounds[uid] = bound
	}
	c.index++
	req := &intra.TunnelRequest{
		Mod:    guildModID,
		Seq:    op,
		Obj:    c.guildID,
		Index:  c.index,
		ConnId: int32(uid + 200),
		Data:   payload,
	}
	req.Envelope = proto.CloneOf(bound)
	req.Envelope.Bind = false
	req.Envelope.CommandId = rand.Text()
	req.Envelope.DeadlineMs = time.Now().Add(10 * time.Second).UnixMilli()
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(req)
	if err != nil {
		c.t.Fatalf("marshal guild envelope: %v", err)
	}
	sum := sha256.Sum256(raw)
	req.Envelope.Digest = sum[:]

	if err := stream.Send(req); err != nil {
		c.t.Fatalf("send guild seq=%d: %v", op, err)
	}
	resp, err := stream.Recv()
	if err != nil {
		c.t.Fatalf("recv guild seq=%d: %v", op, err)
	}
	if resp.Mod != guildModID || resp.Seq != op || resp.Obj != c.guildID || resp.Index != req.Index {
		c.t.Fatalf("unexpected guild reply framing: %v", resp)
	}
	return decodeGuildReply(c.t, resp.Data)
}

func (c *guildDemoClient) closeStreams() {
	for _, s := range c.streams {
		_ = s.CloseSend()
	}
}

func runGuildDemoSetup(t *testing.T, addr string) {
	t.Helper()
	roomCli := newDemoClient(t, addr, guildDemoID)
	roomCli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
	roomCli.closeStreams()

	g1 := newGuildDemoClient(t, addr)
	missingStream, err := g1.open(18, 2, guildDemoID, demoColor)
	if err != nil {
		t.Fatalf("open missing guild stream: %v", err)
	}
	if err := missingStream.Send(&intra.TunnelRequest{
		Mod:      guildModID,
		Seq:      guildSeqDetail,
		Obj:      guildDemoID,
		Envelope: &binding.Envelope{Bind: true, Uid: 18, Session: rand.Text()},
	}); err != nil {
		t.Fatalf("send missing guild bind: %v", err)
	}
	if _, err := missingStream.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("missing guild code = %v, want NotFound", status.Code(err))
	}

	if r := g1.call(17, 1, guildSeqCreate, []byte{1}); r.code != 0 || r.version != 1 || r.role != 1 {
		t.Fatalf("create guild reply = %+v, want ok v1 leader", r)
	}
	if r := g1.call(17, 1, guildSeqCreate, []byte{1}); r.code != 0 || r.version != 1 {
		t.Fatalf("duplicate create reply = %+v, want idempotent ok v1", r)
	}
	if r := g1.call(18, 2, guildSeqApply, []byte{1}); r.code != 0 || r.version != 2 || r.role != 3 {
		t.Fatalf("apply 18 reply = %+v, want ok v2 applicant", r)
	}
	if r := g1.call(19, 3, guildSeqApply, []byte{1}); r.code != 0 || r.version != 3 || r.role != 3 {
		t.Fatalf("apply 19 reply = %+v, want ok v3 applicant", r)
	}
	if r := g1.call(18, 2, guildSeqApprove, guildApproveData(18)); r.code != 1 {
		t.Fatalf("non-leader approve reply = %+v, want forbidden(1)", r)
	}
	g1.closeStreams()
}

func runGuildDemoApprove(t *testing.T, addr string) {
	t.Helper()
	g2 := newGuildDemoClient(t, addr)
	g2.wantEpoch = 2
	if r := g2.call(17, 1, guildSeqApprove, guildApproveData(18)); r.code != 0 || r.version != 4 || len(r.members) != 2 {
		t.Fatalf("approve 18 reply = %+v, want ok v4 2 members", r)
	}
	if r := g2.call(17, 1, guildSeqApprove, guildApproveData(19)); r.code != 3 {
		t.Fatalf("approve 19 when full = %+v, want full(3)", r)
	}
	if r := g2.call(17, 1, guildSeqApprove, guildApproveData(18)); r.code != 0 || r.version != 4 {
		t.Fatalf("re-approve 18 reply = %+v, want idempotent ok v4", r)
	}
	g2.closeStreams()
}

func runGuildDemoRestore(t *testing.T, addr string) {
	t.Helper()
	g3 := newGuildDemoClient(t, addr)
	g3.wantEpoch = 3
	if r := g3.call(17, 1, guildSeqDetail, []byte{1}); r.code != 0 || r.version != 4 || r.role != 1 || len(r.members) != 2 || len(r.applicants) != 1 {
		t.Fatalf("leader restore detail = %+v, want v4 leader 2 members 1 applicant", r)
	}
	if r := g3.call(18, 2, guildSeqDetail, []byte{1}); r.code != 0 || r.version != 4 || r.role != 2 || len(r.members) != 2 || len(r.applicants) != 0 {
		t.Fatalf("member restore detail = %+v, want v4 member 2 members 0 applicants", r)
	}
	g3.closeStreams()
}

func TestGuildDemoThreeStageLifecycleAndIsolation(t *testing.T) {
	t.Parallel()
	d := startGuildDemo(t, nil, nil, nil)

	runGuildDemoSetup(t, d.addr)
	if ver := d.readGuildIdle(t); ver != 3 {
		t.Fatalf("stage 1 GUILD_IDLE = %d, want 3", ver)
	}

	runGuildDemoApprove(t, d.addr)
	if ver := d.readGuildIdle(t); ver != 4 {
		t.Fatalf("stage 2 GUILD_IDLE = %d, want 4", ver)
	}

	runGuildDemoRestore(t, d.addr)
	if ver := d.readGuildIdle(t); ver != 4 {
		t.Fatalf("stage 3 GUILD_IDLE = %d, want 4", ver)
	}

	rest, err := d.stopAndRead(t)
	if err != nil {
		t.Fatalf("guild shutdown failed: %v", err)
	}
	if rest != "GUILD_SAVED 4\n" {
		t.Fatalf("GUILD_SAVED stdout = %q, want %q", rest, "GUILD_SAVED 4\n")
	}
}

func TestGuildDemoNegativeShutdowns(t *testing.T) {
	t.Parallel()

	t.Run("eof_without_guild", func(t *testing.T) {
		t.Parallel()
		d := startGuildDemo(t, nil, nil, nil)
		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected failure when stopped without created guild")
		}
		if rest != "" {
			t.Fatalf("expected no GUILD_SAVED output on failure, got %q", rest)
		}
	})

	t.Run("drain_failure_propagated", func(t *testing.T) {
		t.Parallel()
		node := newLocalNode(rand.Text())
		repo := newMemoryDirectory(guildDemoID, node)
		guildStore := newMemoryGuildStore(guildDemoID, node)
		d := startGuildDemo(t, node, repo, guildStore)
		cli := newGuildDemoClient(t, d.addr)
		if r := cli.call(17, 1, guildSeqCreate, []byte{1}); r.code != 0 || r.version != 1 {
			t.Fatalf("create guild reply = %+v, want ok v1", r)
		}
		cli.closeStreams()

		node.Retire()

		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected failure when guild drain fails after retire")
		}
		if rest != "" {
			t.Fatalf("expected no GUILD_SAVED output on drain failure, got %q", rest)
		}
	})
}
