package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestRunRejectsArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--uid", "17"}, {"extra"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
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

type runningPlayerDemo struct {
	addr         string
	bootID       string
	activationID string
	stdinW       *io.PipeWriter
	stdoutR      *bufio.Reader
	done         chan error
}

func startPlayerDemo(t *testing.T, node *localNode, repo *memoryUserRepo) *runningPlayerDemo {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		if node != nil && repo != nil {
			done <- serve(t.Context(), node, repo, stdinR, stdoutW, io.Discard)
			return
		}
		done <- run(t.Context(), nil, stdinR, stdoutW, io.Discard)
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
	if len(fields) != 4 || fields[0] != "READY" || !strings.HasPrefix(fields[1], "127.0.0.1:") || fields[2] == "" || fields[3] == "" {
		t.Fatalf("invalid READY line: %q", line)
	}
	return &runningPlayerDemo{
		addr:         fields[1],
		bootID:       fields[2],
		activationID: fields[3],
		stdinW:       stdinW,
		stdoutR:      br,
		done:         done,
	}
}

func (d *runningPlayerDemo) stopAndRead(t *testing.T) (string, error) {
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
		t.Fatal("timed out waiting for playerdemo shutdown")
		return "", nil
	}
}

func openPlayerTunnel(t *testing.T, cc *grpc.ClientConn, uid int64, color string) (intra.TunnelService_TunnelClient, error) {
	t.Helper()
	uidStr := strconv.FormatInt(uid, 10)
	md := metadata.Pairs(
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxStatus, "1",
		xcontext.CtxColor, color,
		xcontext.CtxSID, "1",
	)
	return intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(t.Context(), md))
}

func bindPlayerSession(t *testing.T, cc *grpc.ClientConn, d *runningPlayerDemo, session string) intra.TunnelService_TunnelClient {
	t.Helper()
	stream, err := openPlayerTunnel(t, cc, demoUID, demoColor)
	if err != nil {
		t.Fatalf("open player tunnel: %v", err)
	}
	if err := stream.Send(&intra.TunnelRequest{
		Obj:      demoUID,
		Envelope: &binding.Envelope{Bind: true, Uid: demoUID, Session: session},
	}); err != nil {
		t.Fatalf("send bind: %v", err)
	}
	ack, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv bind ack: %v", err)
	}
	env := ack.GetEnvelope()
	if ack.GetObj() != demoUID || !env.GetBind() || env.GetUid() != demoUID || env.GetSession() != session ||
		env.GetEpoch() != 1 || env.GetBootId() != d.bootID || env.GetActivationId() != d.activationID {
		t.Fatalf("unexpected bind ack: %v", ack)
	}
	return stream
}

func TestPlayerDemoEndToEnd(t *testing.T) {
	t.Parallel()
	d := startPlayerDemo(t, nil, nil)

	cc, err := grpc.NewClient(d.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	// Health check must report SERVING.
	hr, err := healthpb.NewHealthClient(cc).Check(t.Context(), &healthpb.HealthCheckRequest{Service: playerServiceName})
	if err != nil || hr.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health check = (%v, %v), want SERVING", hr, err)
	}

	// Wrong color and non-17 UID must be rejected.
	badColor, err := openPlayerTunnel(t, cc, demoUID, "red")
	if err != nil {
		t.Fatalf("open wrong color: %v", err)
	}
	if _, err := badColor.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong color code = %v, want PermissionDenied", status.Code(err))
	}

	wrongUID, err := openPlayerTunnel(t, cc, 18, demoColor)
	if err != nil {
		t.Fatalf("open wrong uid: %v", err)
	}
	if err := wrongUID.Send(&intra.TunnelRequest{
		Obj:      18,
		Envelope: &binding.Envelope{Bind: true, Uid: 18, Session: rand.Text()},
	}); err != nil {
		t.Fatalf("send wrong uid bind: %v", err)
	}
	if _, err := wrongUID.Recv(); err == nil {
		t.Fatal("wrong uid bind unexpectedly succeeded")
	}

	// First bound session: verify gameplay frame is rejected (bind-only).
	s1 := bindPlayerSession(t, cc, d, "sess-1")
	if err := s1.Send(&intra.TunnelRequest{Obj: demoUID, Index: 1}); err != nil {
		t.Fatalf("send gameplay frame: %v", err)
	}
	if _, err := s1.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("gameplay frame code = %v, want PermissionDenied", status.Code(err))
	}

	// Second bound session with distinct session ID reuses the same activation.
	s2 := bindPlayerSession(t, cc, d, "sess-2")
	_ = s2.CloseSend()

	rest, err := d.stopAndRead(t)
	if err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if rest != "RELEASED 17 1\n" {
		t.Fatalf("stdout = %q, want %q", rest, "RELEASED 17 1\n")
	}
}

func TestPlayerDemoNegativeShutdowns(t *testing.T) {
	t.Parallel()
	t.Run("no_bind_acks", testPlayerNoBindAcks)
	t.Run("only_one_bind_ack", testPlayerOnlyOneBindAck)
	t.Run("duplicate_session_id", testPlayerDuplicateSessionID)
	t.Run("release_failure_on_stop", testPlayerReleaseFailureOnStop)
}

func testPlayerNoBindAcks(t *testing.T) {
	t.Parallel()
	d := startPlayerDemo(t, nil, nil)
	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure without bind ACKs")
	}
	if rest != "" {
		t.Fatalf("expected no RELEASED output, got %q", rest)
	}
}

func testPlayerOnlyOneBindAck(t *testing.T) {
	t.Parallel()
	d := startPlayerDemo(t, nil, nil)
	cc, err := grpc.NewClient(d.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	s1 := bindPlayerSession(t, cc, d, "sess-only")
	_ = s1.CloseSend()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure with only 1 bind ACK")
	}
	if rest != "" {
		t.Fatalf("expected no RELEASED output, got %q", rest)
	}
}

func testPlayerDuplicateSessionID(t *testing.T) {
	t.Parallel()
	d := startPlayerDemo(t, nil, nil)
	cc, err := grpc.NewClient(d.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	s1 := bindPlayerSession(t, cc, d, "same-session")
	_ = s1.CloseSend()
	s2 := bindPlayerSession(t, cc, d, "same-session")
	_ = s2.CloseSend()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when both ACKs share the same session ID")
	}
	if rest != "" {
		t.Fatalf("expected no RELEASED output, got %q", rest)
	}
}

func testPlayerReleaseFailureOnStop(t *testing.T) {
	t.Parallel()
	node := newLocalNode(rand.Text())
	repo := newMemoryUserRepo(node, true)
	d := startPlayerDemo(t, node, repo)
	cc, err := grpc.NewClient(d.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc new client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	s1 := bindPlayerSession(t, cc, d, "sess-a")
	_ = s1.CloseSend()
	s2 := bindPlayerSession(t, cc, d, "sess-b")
	_ = s2.CloseSend()

	// Bump stored version so Release is fenced during Manager.Stop.
	repo.mu.Lock()
	repo.version++
	repo.mu.Unlock()

	rest, err := d.stopAndRead(t)
	if err == nil {
		t.Fatal("expected failure when Release fails during shutdown")
	}
	if rest != "" {
		t.Fatalf("expected no RELEASED output on release failure, got %q", rest)
	}
}
