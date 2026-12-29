package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestParseRoomID(t *testing.T) {
	t.Parallel()
	valid := []struct {
		arg  string
		want int64
	}{
		{"1", 1},
		{"72", 72},
		{strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.arg, func(t *testing.T) {
			t.Parallel()
			got, err := parseRoomID([]string{"--room", tc.arg}, io.Discard)
			if err != nil || got != tc.want {
				t.Fatalf("parseRoomID(%q) = (%d, %v), want (%d, nil)", tc.arg, got, err, tc.want)
			}
		})
	}

	invalid := [][]string{
		nil,
		{"--room", ""},
		{"--room", "0"},
		{"--room", "-1"},
		{"--room", "abc"},
		{"--room", "+72"},
		{"--room", "072"},
		{"--room", "9223372036854775808"},
		{"--room", "72", "extra"},
		{"--unknown", "1"},
	}
	for i, args := range invalid {
		t.Run(fmt.Sprintf("invalid_%d", i), func(t *testing.T) {
			t.Parallel()
			var stdout bytes.Buffer
			if err := run(t.Context(), args, strings.NewReader(""), &stdout, io.Discard); err == nil {
				t.Fatalf("run(%v) succeeded, want error", args)
			}
			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout on invalid args: %q", stdout.String())
			}
		})
	}
}

type runningDemo struct {
	addr    string
	bootID  string
	stdinW  *io.PipeWriter
	stdoutR *bufio.Reader
	done    chan error
}

func startDemo(t *testing.T, roomID int64, node *localNode, repo *memoryDirectory) *runningDemo {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		if node != nil && repo != nil {
			done <- serve(t.Context(), roomID, node, repo, stdinR, stdoutW, io.Discard)
			return
		}
		done <- run(t.Context(), []string{"--room", strconv.FormatInt(roomID, 10)}, stdinR, stdoutW, io.Discard)
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		_ = stdoutR.Close()
	})
	br := bufio.NewReader(stdoutR)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read READY: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "READY" || !strings.HasPrefix(fields[1], "127.0.0.1:") || fields[2] == "" {
		t.Fatalf("invalid READY line: %q", line)
	}
	return &runningDemo{addr: fields[1], bootID: fields[2], stdinW: stdinW, stdoutR: br, done: done}
}

func (d *runningDemo) stopAndRead(t *testing.T) (string, error) {
	t.Helper()
	if err := d.stdinW.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	rest, err := io.ReadAll(d.stdoutR)
	if err != nil {
		t.Fatalf("read remaining stdout: %v", err)
	}
	select {
	case runErr := <-d.done:
		return string(rest), runErr
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for roomdemo shutdown")
		return "", nil
	}
}

type demoClient struct {
	t       *testing.T
	cc      *grpc.ClientConn
	client  intra.TunnelServiceClient
	roomID  int64
	streams map[int64]intra.TunnelService_TunnelClient
	bounds  map[int64]*binding.Envelope
	index   int32
}

func newDemoClient(t *testing.T, addr string, roomID int64) *demoClient {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return &demoClient{
		t:       t,
		cc:      cc,
		client:  intra.NewTunnelServiceClient(cc),
		roomID:  roomID,
		streams: make(map[int64]intra.TunnelService_TunnelClient),
		bounds:  make(map[int64]*binding.Envelope),
	}
}

func (c *demoClient) open(uid, oid int64, statusVal, color string) (intra.TunnelService_TunnelClient, error) {
	md := metadata.Pairs(
		xcontext.CtxUID, strconv.FormatInt(uid, 10),
		xcontext.CtxOID, strconv.FormatInt(oid, 10),
		xcontext.CtxStatus, statusVal,
		xcontext.CtxColor, color,
	)
	return c.client.Tunnel(metadata.NewOutgoingContext(c.t.Context(), md))
}

func (c *demoClient) call(uid int64, op seq.RoomSeq, in, out proto.Message) {
	c.t.Helper()
	stream := c.streams[uid]
	if stream == nil {
		var err error
		stream, err = c.open(uid, c.roomID, "1", demoColor)
		if err != nil {
			c.t.Fatalf("open stream uid=%d: %v", uid, err)
		}
		c.streams[uid] = stream
	}
	bound := c.bounds[uid]
	if bound == nil {
		e := &binding.Envelope{Bind: true, Uid: uid, Session: rand.Text()}
		if err := stream.Send(&intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(op), Obj: c.roomID, Envelope: e}); err != nil {
			c.t.Fatalf("send bind uid=%d: %v", uid, err)
		}
		ack, err := stream.Recv()
		if err != nil {
			c.t.Fatalf("recv bind uid=%d: %v", uid, err)
		}
		bound = ack.GetEnvelope()
		if ack.Obj != c.roomID || !bound.GetBind() || bound.Uid != uid || bound.Epoch != 1 || bound.BootId == "" || bound.ActivationId == "" {
			c.t.Fatalf("invalid bind ack: %v", ack)
		}
		c.bounds[uid] = bound
	}
	c.index++
	data, err := proto.Marshal(in)
	if err != nil {
		c.t.Fatalf("marshal %v: %v", op, err)
	}
	req := &intra.TunnelRequest{
		Mod:    int32(mod.ModuleID_Room),
		Seq:    int32(op),
		Obj:    c.roomID,
		Index:  c.index,
		ConnId: int32(uid + 100),
		Data:   data,
	}
	req.Envelope = proto.CloneOf(bound)
	req.Envelope.Bind = false
	req.Envelope.CommandId = rand.Text()
	req.Envelope.DeadlineMs = time.Now().Add(10 * time.Second).UnixMilli()
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(req)
	if err != nil {
		c.t.Fatalf("marshal envelope: %v", err)
	}
	sum := sha256.Sum256(raw)
	req.Envelope.Digest = sum[:]

	if err := stream.Send(req); err != nil {
		c.t.Fatalf("send %v: %v", op, err)
	}
	resp, err := stream.Recv()
	if err != nil {
		c.t.Fatalf("recv %v: %v", op, err)
	}
	if err := proto.Unmarshal(resp.Data, out); err != nil {
		c.t.Fatalf("unmarshal %v: %v", op, err)
	}
	fields := out.ProtoReflect()
	if fields.Get(fields.Descriptor().Fields().ByName("code")).Enum() != 1 {
		c.t.Fatalf("%v failed: %v", op, out)
	}
}

func (c *demoClient) closeStreams() {
	for _, s := range c.streams {
		_ = s.CloseSend()
	}
}

func TestRoomDemoLifecycleAndBoundaryIDs(t *testing.T) {
	t.Parallel()
	var boots sync.Map
	for _, roomID := range []int64{1, 72, math.MaxInt64} {
		t.Run(strconv.FormatInt(roomID, 10), func(t *testing.T) {
			t.Parallel()
			d := startDemo(t, roomID, nil, nil)
			if _, duplicate := boots.LoadOrStore(d.bootID, true); duplicate {
				t.Fatalf("duplicate boot ID %q", d.bootID)
			}
			cli := newDemoClient(t, d.addr, roomID)

			checkRoomAdmission(t, cli, roomID)
			// Run two-player scenario: create(17) -> request(82) -> detail(17) -> approve(17) -> detail(82,17).
			cli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
			cli.call(82, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: roomID}, &msg.SCRequestToJoinRoom{})
			pending := new(msg.SCRoomDetail)
			cli.call(17, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, pending)
			if len(pending.GetRoom().GetRequests()) != 1 || pending.Room.Requests[0] != 82 {
				t.Fatalf("expected pending request from 82, got %v", pending)
			}
			cli.call(17, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: 82}, &msg.SCApproveRequestToJoinRoom{})
			for _, uid := range []int64{82, 17} {
				detail := new(msg.SCRoomDetail)
				cli.call(uid, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, detail)
				r := detail.GetRoom()
				if r.GetBasic().GetId() != roomID || len(r.GetMembers()) != 2 || len(r.GetRequests()) != 0 {
					t.Fatalf("unexpected detail for uid=%d: %v", uid, detail)
				}
			}
			cli.closeStreams()

			rest, err := d.stopAndRead(t)
			if err != nil {
				t.Fatalf("shutdown failed: %v", err)
			}
			fields := strings.Fields(rest)
			wantID := strconv.FormatInt(roomID, 10)
			if len(fields) != 3 || fields[0] != "SAVED" || fields[1] != wantID || !strings.HasSuffix(rest, "\n") {
				t.Fatalf("unexpected SAVED stdout: %q", rest)
			}
			ver, err := strconv.ParseInt(fields[2], 10, 64)
			if err != nil || ver < 2 {
				t.Fatalf("unexpected saved version %q (err=%v)", fields[2], err)
			}
		})
	}
}

func TestRoomDemoNegativeShutdowns(t *testing.T) {
	t.Parallel()

	t.Run("eof_without_room", func(t *testing.T) {
		t.Parallel()
		d := startDemo(t, 72, nil, nil)
		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected failure when stopped without created room")
		}
		if rest != "" {
			t.Fatalf("expected no SAVED output on failure, got %q", rest)
		}
	})

	t.Run("incomplete_unapproved_request", func(t *testing.T) {
		t.Parallel()
		d := startDemo(t, 72, nil, nil)
		cli := newDemoClient(t, d.addr, 72)
		cli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
		cli.call(82, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: 72}, &msg.SCRequestToJoinRoom{})
		cli.closeStreams()

		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected failure when member 82 is still pending")
		}
		if rest != "" {
			t.Fatalf("expected no SAVED output on incomplete room, got %q", rest)
		}
	})

	t.Run("drain_failure_propagated", func(t *testing.T) {
		t.Parallel()
		node := newLocalNode(rand.Text())
		repo := newMemoryDirectory(72, node)
		d := startDemo(t, 72, node, repo)
		cli := newDemoClient(t, d.addr, 72)
		cli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
		cli.call(82, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: 72}, &msg.SCRequestToJoinRoom{})
		cli.call(17, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: 82}, &msg.SCApproveRequestToJoinRoom{})
		cli.closeStreams()

		// Retire node before EOF so DrainResult fails when committing/releasing.
		node.Retire()

		rest, err := d.stopAndRead(t)
		if err == nil {
			t.Fatal("expected failure when DrainResult returns error")
		}
		if rest != "" {
			t.Fatalf("expected no SAVED output on drain failure, got %q", rest)
		}
	})
}

func checkRoomAdmission(t *testing.T, cli *demoClient, roomID int64) {
	t.Helper()
	// Verify gRPC health service reports SERVING.
	hc := healthpb.NewHealthClient(cli.cc)
	hr, err := hc.Check(t.Context(), &healthpb.HealthCheckRequest{Service: roomServiceName})
	if err != nil || hr.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health check = (%v, %v), want SERVING", hr, err)
	}

	// Verify wrong room ID and wrong metadata are rejected.
	badRoomID := int64(2)
	if roomID == 2 {
		badRoomID = 3
	}
	wrongRoom, err := cli.open(17, badRoomID, "1", demoColor)
	if err != nil {
		t.Fatalf("open wrong room: %v", err)
	}
	if err := wrongRoom.Send(&intra.TunnelRequest{
		Mod:      int32(mod.ModuleID_Room),
		Seq:      int32(seq.RoomSeq_CreateRoom),
		Obj:      badRoomID,
		Envelope: &binding.Envelope{Bind: true, Uid: 17, Session: rand.Text()},
	}); err != nil {
		t.Fatalf("send wrong room bind: %v", err)
	}
	if _, err := wrongRoom.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("wrong room bind code = %v, want NotFound", status.Code(err))
	}

	badColor, err := cli.open(17, roomID, "1", "red")
	if err != nil {
		t.Fatalf("open wrong color: %v", err)
	}
	if _, err := badColor.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong color code = %v, want PermissionDenied", status.Code(err))
	}
}
