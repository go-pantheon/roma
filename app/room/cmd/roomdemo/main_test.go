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

const idleTestTimeout = 45 * time.Second

func TestParseRoomID(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		args []string
		want options
	}{
		{name: "min", args: []string{"--room", "1"}, want: options{roomID: 1}},
		{name: "typical", args: []string{"--room", "72"}, want: options{roomID: 72}},
		{name: "max", args: []string{"--room", strconv.FormatInt(math.MaxInt64, 10)}, want: options{roomID: math.MaxInt64}},
		{name: "idle_after", args: []string{"--room", "901", "--idle"}, want: options{roomID: 901, idle: true}},
		{name: "idle_before", args: []string{"--idle", "--room", "901"}, want: options{roomID: 901, idle: true}},
		{name: "idle_false", args: []string{"--room", "72", "--idle=false"}, want: options{roomID: 72, idle: false}},
		{name: "guild", args: []string{"--guild"}, want: options{roomID: guildDemoID, guild: true}},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseOptions(tc.args, io.Discard)
			if err != nil || got != tc.want {
				t.Fatalf("parseOptions(%v) = (%+v, %v), want (%+v, nil)", tc.args, got, err, tc.want)
			}
		})
	}

	invalid := [][]string{
		nil,
		{"--idle"},
		{"--room", ""},
		{"--room", "0"},
		{"--room", "0", "--idle"},
		{"--room", "-1"},
		{"--room", "abc"},
		{"--room", "+72"},
		{"--room", "072"},
		{"--room", "9223372036854775808"},
		{"--room", "72", "extra"},
		{"--room", "72", "--idle", "extra"},
		{"--guild", "--room", "72"},
		{"--room", "72", "--guild"},
		{"--guild", "--idle"},
		{"--guild", "--idle=false"},
		{"--guild=false"},
		{"--room", "72", "--guild=false"},
		{"--guild", "72"},
		{"--guild", "extra"},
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
	return startDemoWithOpts(t, options{roomID: roomID}, node, repo)
}

func startDemoWithOpts(t *testing.T, opts options, node *localNode, repo *memoryDirectory) *runningDemo {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		if node != nil && repo != nil {
			done <- serve(t.Context(), opts, node, repo, stdinR, stdoutW, io.Discard)
			return
		}
		args := []string{"--room", strconv.FormatInt(opts.roomID, 10)}
		if opts.idle {
			args = append(args, "--idle")
		}
		done <- run(t.Context(), args, stdinR, stdoutW, io.Discard)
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

func (d *runningDemo) readIdle(t *testing.T, roomID int64) int64 {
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
			t.Fatalf("read IDLE: %v", res.err)
		}
		fields := strings.Fields(res.line)
		wantID := strconv.FormatInt(roomID, 10)
		if len(fields) != 4 || fields[0] != "IDLE" || fields[1] != wantID || fields[2] != "1" || !strings.HasSuffix(res.line, "\n") {
			t.Fatalf("invalid IDLE line: %q", res.line)
		}
		ver, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || ver < 2 {
			t.Fatalf("invalid IDLE version %q (err=%v)", fields[3], err)
		}
		return ver
	case <-time.After(idleTestTimeout):
		t.Fatalf("timed out waiting for IDLE line for room %d", roomID)
		return 0
	}
}

func (d *runningDemo) waitExit(t *testing.T) (string, error) {
	t.Helper()
	var runErr error
	select {
	case runErr = <-d.done:
	case <-time.After(idleTestTimeout):
		t.Fatal("timed out waiting for roomdemo exit")
	}
	_ = d.stdinW.Close()
	rest, err := io.ReadAll(d.stdoutR)
	if err != nil {
		t.Fatalf("read remaining stdout: %v", err)
	}
	return string(rest), runErr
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
	t         *testing.T
	cc        *grpc.ClientConn
	client    intra.TunnelServiceClient
	roomID    int64
	wantEpoch int64
	streams   map[int64]intra.TunnelService_TunnelClient
	bounds    map[int64]*binding.Envelope
	index     int32
}

func newDemoClient(t *testing.T, addr string, roomID int64) *demoClient {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return &demoClient{
		t:         t,
		cc:        cc,
		client:    intra.NewTunnelServiceClient(cc),
		roomID:    roomID,
		wantEpoch: 1,
		streams:   make(map[int64]intra.TunnelService_TunnelClient),
		bounds:    make(map[int64]*binding.Envelope),
	}
}

func (c *demoClient) open(uid, oid int64, color string) (intra.TunnelService_TunnelClient, error) {
	md := metadata.Pairs(
		xcontext.CtxUID, strconv.FormatInt(uid, 10),
		xcontext.CtxOID, strconv.FormatInt(oid, 10),
		xcontext.CtxSID, "1",
		xcontext.CtxStatus, "1",
		xcontext.CtxColor, color,
	)
	return c.client.Tunnel(metadata.NewOutgoingContext(c.t.Context(), md))
}

func (c *demoClient) call(uid int64, op seq.RoomSeq, in, out proto.Message) {
	c.t.Helper()
	stream := c.streams[uid]
	if stream == nil {
		var err error
		stream, err = c.open(uid, c.roomID, demoColor)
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
		if ack.Obj != c.roomID || !bound.GetBind() || bound.Uid != uid || bound.Epoch != c.wantEpoch || bound.BootId == "" || bound.ActivationId == "" {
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
	wrongRoom, err := cli.open(17, badRoomID, demoColor)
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

	badColor, err := cli.open(17, roomID, "red")
	if err != nil {
		t.Fatalf("open wrong color: %v", err)
	}
	if _, err := badColor.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong color code = %v, want PermissionDenied", status.Code(err))
	}
}

func runTwoPlayerR2(t *testing.T, cli *demoClient, roomID int64) *msg.RoomProto {
	t.Helper()
	cli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
	cli.call(82, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: roomID}, &msg.SCRequestToJoinRoom{})
	pending := new(msg.SCRoomDetail)
	cli.call(17, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, pending)
	if len(pending.GetRoom().GetRequests()) != 1 || pending.Room.Requests[0] != 82 {
		t.Fatalf("expected pending request from 82, got %v", pending)
	}
	cli.call(17, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: 82}, &msg.SCApproveRequestToJoinRoom{})
	var ownerView *msg.RoomProto
	for _, uid := range []int64{82, 17} {
		detail := new(msg.SCRoomDetail)
		cli.call(uid, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, detail)
		r := detail.GetRoom()
		if r.GetBasic().GetId() != roomID || len(r.GetMembers()) != 2 || len(r.GetRequests()) != 0 {
			t.Fatalf("unexpected detail for uid=%d: %v", uid, detail)
		}
		if uid == 17 {
			ownerView = r
		}
	}
	return ownerView
}

func TestRoomDemoIdleReactivation(t *testing.T) {
	t.Parallel()
	const roomID int64 = 901
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)

	cli1 := newDemoClient(t, d.addr, roomID)
	checkRoomAdmission(t, cli1, roomID)
	before := runTwoPlayerR2(t, cli1, roomID)
	firstActID := cli1.bounds[17].ActivationId
	if cli1.bounds[17].BootId != d.bootID || firstActID == "" {
		t.Fatalf("unexpected epoch 1 binding: %v", cli1.bounds[17])
	}
	cli1.closeStreams()

	idleVer := d.readIdle(t, roomID)

	cli2 := newDemoClient(t, d.addr, roomID)
	cli2.wantEpoch = 2
	for _, uid := range []int64{17, 82} {
		detail := new(msg.SCRoomDetail)
		cli2.call(uid, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, detail)
		r := detail.GetRoom()
		if r.GetBasic().GetId() != roomID || len(r.GetMembers()) != 2 || len(r.GetRequests()) != 0 {
			t.Fatalf("unexpected resumed detail for uid=%d: %v", uid, detail)
		}
		if uid == 17 && !proto.Equal(before, r) {
			t.Fatalf("room snapshot changed after idle reactivation:\nbefore: %v\nafter:  %v", before, r)
		}
	}
	if cli2.bounds[17].BootId != d.bootID || cli2.bounds[17].ActivationId == firstActID || cli2.bounds[82].ActivationId != cli2.bounds[17].ActivationId {
		t.Fatalf("unexpected epoch 2 bindings: owner=%v guest=%v firstAct=%q", cli2.bounds[17], cli2.bounds[82], firstActID)
	}
	cli2.closeStreams()

	rest, err := d.stopAndRead(t)
	if err != nil {
		t.Fatalf("idle shutdown failed: %v", err)
	}
	wantSaved := fmt.Sprintf("SAVED %d %d\n", roomID, idleVer)
	if rest != wantSaved {
		t.Fatalf("SAVED stdout = %q, want %q", rest, wantSaved)
	}
}

func TestRoomDemoIdleNegativeCases(t *testing.T) {
	t.Parallel()
	t.Run("eof_before_idle_release", testIdleEOFBeforeRelease)
	t.Run("idle_without_resume", testIdleWithoutResume)
	t.Run("release_failure_blocks_progress", testIdleReleaseFailureBlocksProgress)
	t.Run("incomplete_room_idle_release_rejected", testIdleIncompleteRoomRejected)
	t.Run("recovery_mutation_rejected", testIdleRecoveryMutationRejected)
	t.Run("wrong_room_id_on_resume", testIdleWrongRoomIDOnResume)
	t.Run("second_release_failure_rejected", testIdleSecondReleaseFailureRejected)
}

func testIdleEOFBeforeRelease(t *testing.T) {
	t.Parallel()
	const roomID int64 = 908
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)
	cli := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli, roomID)
	cli.closeStreams()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when stopped before idle release and reactivation")
	}
	if rest != "" {
		t.Fatalf("expected no IDLE or SAVED output, got %q", rest)
	}
}

func testIdleWithoutResume(t *testing.T) {
	t.Parallel()
	const roomID int64 = 902
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)
	cli := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli, roomID)
	cli.closeStreams()

	_ = d.readIdle(t, roomID)
	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when stopped after idle release without epoch 2 resume")
	}
	if rest != "" {
		t.Fatalf("expected no SAVED output without resume, got %q", rest)
	}
}

func waitForSavedMembers(t *testing.T, repo *memoryDirectory) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := repo.Load(repo.roomID)
		if err == nil && len(st.Members) == 2 && len(st.Requests) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for room %d checkpoint save", repo.roomID)
}

func testIdleReleaseFailureBlocksProgress(t *testing.T) {
	t.Parallel()
	const roomID int64 = 903
	node := newLocalNode(rand.Text())
	repo := newMemoryDirectory(roomID, node)
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, node, repo)
	cli := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli, roomID)
	cli.closeStreams()

	waitForSavedMembers(t, repo)
	// Bump persisted version so the existing Release version check fences unload.
	repo.mu.Lock()
	repo.state.Version++
	repo.mu.Unlock()

	rest, err := d.waitExit(t)
	if err == nil {
		t.Fatal("expected failure when natural idle release fails")
	}
	if rest != "" {
		t.Fatalf("expected no IDLE or SAVED output on release failure, got %q", rest)
	}
	if len(repo.Audit().Releases) != 0 || !repo.Held() {
		t.Fatalf("release failure unexpectedly changed state: held=%t audit=%+v", repo.Held(), repo.Audit())
	}
}

func testIdleIncompleteRoomRejected(t *testing.T) {
	t.Parallel()
	const roomID int64 = 904
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)
	cli := newDemoClient(t, d.addr, roomID)
	cli.call(17, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, &msg.SCCreateRoom{})
	cli.call(82, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: roomID}, &msg.SCRequestToJoinRoom{})
	cli.closeStreams()

	rest, err := d.waitExit(t)
	if err == nil {
		t.Fatal("expected failure when incomplete room is idle-released")
	}
	if rest != "" {
		t.Fatalf("expected no IDLE or SAVED output for incomplete room, got %q", rest)
	}
}

func testIdleRecoveryMutationRejected(t *testing.T) {
	t.Parallel()
	const roomID int64 = 905
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)
	cli1 := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli1, roomID)
	cli1.closeStreams()

	_ = d.readIdle(t, roomID)

	cli2 := newDemoClient(t, d.addr, roomID)
	cli2.wantEpoch = 2
	cli2.call(17, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, new(msg.SCRoomDetail))
	cli2.call(17, seq.RoomSeq_InviteToJoinRoom, &msg.CSInviteToJoinRoom{UserId: 99}, &msg.SCInviteToJoinRoom{})
	cli2.closeStreams()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when recovery phase mutates and saves room")
	}
	if rest != "" {
		t.Fatalf("expected no SAVED output after recovery mutation, got %q", rest)
	}
}

func testIdleWrongRoomIDOnResume(t *testing.T) {
	t.Parallel()
	const roomID int64 = 906
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, nil, nil)
	cli1 := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli1, roomID)
	cli1.closeStreams()

	_ = d.readIdle(t, roomID)

	cli2 := newDemoClient(t, d.addr, roomID+1)
	wrongStream, err := cli2.open(17, roomID+1, demoColor)
	if err != nil {
		t.Fatalf("open wrong room on resume: %v", err)
	}
	if err := wrongStream.Send(&intra.TunnelRequest{
		Mod:      int32(mod.ModuleID_Room),
		Seq:      int32(seq.RoomSeq_RoomDetail),
		Obj:      roomID + 1,
		Envelope: &binding.Envelope{Bind: true, Uid: 17, Session: rand.Text()},
	}); err != nil {
		t.Fatalf("send wrong room resume bind: %v", err)
	}
	if _, err := wrongStream.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("wrong room resume bind code = %v, want NotFound", status.Code(err))
	}

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure after wrong room ID resume attempt")
	}
	if rest != "" {
		t.Fatalf("expected no SAVED output after wrong room ID resume, got %q", rest)
	}
}

func testIdleSecondReleaseFailureRejected(t *testing.T) {
	t.Parallel()
	const roomID int64 = 909
	node := newLocalNode(rand.Text())
	repo := newMemoryDirectory(roomID, node)
	d := startDemoWithOpts(t, options{roomID: roomID, idle: true}, node, repo)
	cli1 := newDemoClient(t, d.addr, roomID)
	runTwoPlayerR2(t, cli1, roomID)
	cli1.closeStreams()

	_ = d.readIdle(t, roomID)

	cli2 := newDemoClient(t, d.addr, roomID)
	cli2.wantEpoch = 2
	cli2.call(17, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, new(msg.SCRoomDetail))
	cli2.call(82, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: roomID}, new(msg.SCRoomDetail))
	cli2.closeStreams()

	// Bump persisted version so the existing Release version check fences drain.
	repo.mu.Lock()
	repo.state.Version++
	repo.mu.Unlock()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when second release fails during drain")
	}
	if rest != "" {
		t.Fatalf("expected no SAVED output on second release failure, got %q", rest)
	}
}
