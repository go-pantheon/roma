package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestResolveSIDEnvContract(t *testing.T) {
	t.Parallel()

	t.Run("unset_defaults_to_1", func(t *testing.T) {
		t.Parallel()
		sid, err := startup.ResolveServerID(func(string) (string, bool) { return "", false })
		require.NoError(t, err)
		require.Equal(t, startup.ServerID(startup.DefaultServerID), sid)
	})

	for _, tc := range []struct {
		name string
		raw  string
		want startup.ServerID
	}{
		{name: "explicit_1", raw: "1", want: 1},
		{name: "explicit_7", raw: "7", want: 7},
		{name: "max_int64", raw: "9223372036854775807", want: 9223372036854775807},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			sid, err := startup.ResolveServerID(func(key string) (string, bool) {
				if key == startup.EnvServerID {
					return tc.raw, true
				}
				return "", false
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, sid)
		})
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "zero", raw: "0"},
		{name: "negative_one", raw: "-1"},
		{name: "negative_seven", raw: "-7"},
		{name: "leading_zero_one", raw: "01"},
		{name: "leading_zero_seven", raw: "07"},
		{name: "leading_plus_one", raw: "+1"},
		{name: "leading_plus_seven", raw: "+7"},
		{name: "leading_space", raw: " 7"},
		{name: "trailing_space", raw: "7 "},
		{name: "trailing_newline", raw: "7\n"},
		{name: "overflow", raw: "9223372036854775808"},
		{name: "underscore", raw: "1_000"},
		{name: "alpha", raw: "abc"},
		{name: "float", raw: "7.0"},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			sid, err := startup.ResolveServerID(func(key string) (string, bool) {
				if key == startup.EnvServerID {
					return tc.raw, true
				}
				return "", false
			})
			require.ErrorIs(t, err, startup.ErrInvalidServerID)
			require.Zero(t, sid)
		})
	}
}

func TestSIDDemoUIDIsolation(t *testing.T) {
	t.Parallel()

	uid, err := xid.BuildUID(17, 1)
	require.NoError(t, err)
	require.Equal(t, sidDemoUID, uid)
	require.NotEqual(t, demoUID, sidDemoUID)

	repo := newMemoryUserRepoForUID(sidDemoUID, newLocalNode("sid-uid"), false)
	_, _, err = repo.Acquire(t.Context(), demoUID, map[string]any{"version": int64(0)})
	require.ErrorIs(t, err, ownership.ErrMissing)
	require.Zero(t, repo.Snapshot())
}

type runningSIDJourney struct {
	addr    string
	bootID  string
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *bufio.Reader
	done    chan error
}

func startSIDJourneyServer(t *testing.T, sid startup.ServerID, rt sidRuntimeFactory) *runningSIDJourney {
	t.Helper()
	require.NoError(t, loadTestCatalog())

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer func() { _ = stdoutW.Close() }()
		done <- runSIDJourneyServer(t.Context(), sid, stdinR, stdoutW, rt)
	}()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
	})

	br := bufio.NewReader(stdoutR)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.NotContains(t, line, "\r")
	fields := strings.Fields(line)
	require.Len(t, fields, 3, "READY line: %q", line)
	require.Equal(t, "READY", fields[0])
	require.True(t, strings.HasPrefix(fields[1], "127.0.0.1:"))
	require.NotEmpty(t, fields[2])

	return &runningSIDJourney{
		addr:    fields[1],
		bootID:  fields[2],
		stdinR:  stdinR,
		stdinW:  stdinW,
		stdoutR: br,
		done:    done,
	}
}

func (d *runningSIDJourney) stopWithLine(t *testing.T, input string) (string, error) {
	t.Helper()
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		if input != "" {
			_, _ = io.WriteString(d.stdinW, input)
		}
		_ = d.stdinW.Close()
	}()
	rest, err := io.ReadAll(d.stdoutR)
	require.NoError(t, err)
	select {
	case runErr := <-d.done:
		_ = d.stdinR.Close()
		<-writeDone
		return string(rest), runErr
	case <-time.After(10 * time.Second):
		_ = d.stdinR.Close()
		<-writeDone
		t.Fatal("timed out waiting for sid-journey shutdown")
		return "", nil
	}
}

func dialSIDJourney(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func openSIDTunnel(ctx context.Context, cc *grpc.ClientConn, uid, sid int64) (intra.TunnelService_TunnelClient, error) {
	uidStr := strconv.FormatInt(uid, 10)
	md := metadata.Pairs(
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxStatus, "1",
		xcontext.CtxColor, demoColor,
		xcontext.CtxSID, strconv.FormatInt(sid, 10),
	)
	return intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(ctx, md))
}

func bindSIDTunnel(t *testing.T, stream intra.TunnelService_TunnelClient, uid int64, session string) *binding.Envelope {
	t.Helper()
	require.NoError(t, stream.Send(&intra.TunnelRequest{
		Obj:      uid,
		Envelope: ownership.Binding(uid, session, ownership.Token{}),
	}))
	ack, err := stream.Recv()
	require.NoError(t, err)
	env := ack.GetEnvelope()
	require.Equal(t, uid, ack.GetObj())
	require.True(t, env.GetBind())
	require.Equal(t, uid, env.GetUid())
	require.Equal(t, session, env.GetSession())
	require.Empty(t, env.GetRedirectBoot())
	return env
}

func sendSIDCommand(t *testing.T, stream intra.TunnelService_TunnelClient, b *binding.Envelope, index int32, mod climod.ModuleID, seq int32, cmdID string, payload proto.Message, out proto.Message) {
	t.Helper()
	rawPayload, err := proto.Marshal(payload)
	require.NoError(t, err)
	e := ownership.Reply(b)
	e.CommandId = cmdID
	e.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
	req := &intra.TunnelRequest{
		Index:    index,
		Mod:      int32(mod),
		Seq:      seq,
		Obj:      b.GetUid(),
		Data:     rawPayload,
		Envelope: e,
	}
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	require.NoError(t, err)
	sum := sha256.Sum256(wire)
	e.Digest = sum[:]

	require.NoError(t, stream.Send(req))
	for {
		resp, err := stream.Recv()
		require.NoError(t, err)
		if resp.GetEnvelope().GetCommandId() == "" {
			continue
		}
		require.Equal(t, cmdID, resp.GetEnvelope().GetCommandId())
		require.Equal(t, index, resp.GetIndex())
		require.Equal(t, int32(mod), resp.GetMod())
		require.Equal(t, seq, resp.GetSeq())
		require.NoError(t, proto.Unmarshal(resp.GetData(), out))
		return
	}
}

func execVisit1(t *testing.T, cc *grpc.ClientConn, bootID string, sid int64, name string) (ownership.Token, error) {
	t.Helper()
	stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, sid)
	require.NoError(t, err)
	b := bindSIDTunnel(t, stream, sidDemoUID, "sess-visit-1")
	tok := ownership.TokenOf(b)
	require.Equal(t, int64(1), tok.Epoch)
	require.Equal(t, bootID, tok.BootID)
	require.NotEmpty(t, tok.ActivationID)

	var loginResp climsg.SCLogin
	sendSIDCommand(t, stream, b, 1, climod.ModuleID_User, int32(cliseq.UserSeq_Login), "cmd-login-1", &climsg.CSLogin{}, &loginResp)
	require.Equal(t, climsg.SCLogin_Succeeded, loginResp.GetCode())
	require.True(t, loginResp.GetNewborn())

	var nameResp climsg.SCUpdateName
	sendSIDCommand(t, stream, b, 2, climod.ModuleID_User, int32(cliseq.UserSeq_UpdateName), "cmd-rename-1", &climsg.CSUpdateName{Name: name}, &nameResp)
	require.Equal(t, climsg.SCUpdateName_Succeeded, nameResp.GetCode())

	var hbResp climsg.SCHeartbeat
	sendSIDCommand(t, stream, b, 3, climod.ModuleID_System, int32(cliseq.SystemSeq_Heartbeat), "cmd-hb-1", &climsg.CSHeartbeat{ClientTime: time.Now().Unix()}, &hbResp)
	require.Equal(t, climsg.SCHeartbeat_Succeeded, hbResp.GetCode())

	require.NoError(t, stream.CloseSend())
	_, err = stream.Recv()
	return tok, err
}

func runVisit1(t *testing.T, cc *grpc.ClientConn, bootID string, sid int64) ownership.Token {
	t.Helper()
	tok, err := execVisit1(t, cc, bootID, sid, sidDemoName)
	require.ErrorIs(t, err, io.EOF)
	return tok
}

func execVisit2(t *testing.T, cc *grpc.ClientConn, bootID string, sid int64, wantName string, cancelDisconnect bool) (ownership.Token, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stream, err := openSIDTunnel(ctx, cc, sidDemoUID, sid)
	require.NoError(t, err)
	b := bindSIDTunnel(t, stream, sidDemoUID, "sess-visit-2")
	tok := ownership.TokenOf(b)
	require.Equal(t, int64(2), tok.Epoch)
	require.Equal(t, bootID, tok.BootID)
	require.NotEmpty(t, tok.ActivationID)

	var loginResp climsg.SCLogin
	sendSIDCommand(t, stream, b, 1, climod.ModuleID_User, int32(cliseq.UserSeq_Login), "cmd-login-2", &climsg.CSLogin{}, &loginResp)
	require.Equal(t, climsg.SCLogin_Succeeded, loginResp.GetCode())
	require.False(t, loginResp.GetNewborn())
	require.Equal(t, wantName, loginResp.GetUser().GetBasic().GetName())

	if cancelDisconnect {
		cancel()
		_, err = stream.Recv()
		return tok, err
	}
	require.NoError(t, stream.CloseSend())
	_, err = stream.Recv()
	return tok, err
}

func runVisit2(t *testing.T, cc *grpc.ClientConn, bootID string, sid int64, cancelDisconnect bool) ownership.Token {
	t.Helper()
	tok, err := execVisit2(t, cc, bootID, sid, sidDemoName, cancelDisconnect)
	if cancelDisconnect {
		require.Error(t, err)
	} else {
		require.ErrorIs(t, err, io.EOF)
	}
	return tok
}

func assertNoSIDMarker(t *testing.T, out string) {
	t.Helper()
	require.Empty(t, out)
	require.NotContains(t, out, "SID_SAVED")
	require.NotContains(t, out, "SID_REJECTED")
	require.NotContains(t, out, "SID_OK")
}

func TestSIDJourneyEndToEndSaved(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		sid              startup.ServerID
		wrongSID         int64
		cancelDisconnect bool
	}{
		{name: "sid_7_cancel_disconnect", sid: 7, wrongSID: 1, cancelDisconnect: true},
		{name: "sid_1_eof_disconnect", sid: 1, wrongSID: 7, cancelDisconnect: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := startSIDJourneyServer(t, tc.sid, journeyRuntimeWithSID)
			cc := dialSIDJourney(t, d.addr)

			for _, svc := range []string{"", playerServiceName} {
				hr, err := healthpb.NewHealthClient(cc).Check(t.Context(), &healthpb.HealthCheckRequest{Service: svc})
				require.NoError(t, err)
				require.Equal(t, healthpb.HealthCheckResponse_SERVING, hr.GetStatus())
			}

			// A wrong-SID attempt is rejected without polluting subsequent valid visits.
			badStream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, tc.wrongSID)
			require.NoError(t, err)
			_, err = badStream.Recv()
			require.Equal(t, codes.PermissionDenied, status.Code(err))

			tok1 := runVisit1(t, cc, d.bootID, tc.sid.Int64())
			tok2 := runVisit2(t, cc, d.bootID, tc.sid.Int64(), tc.cancelDisconnect)
			require.NotEqual(t, tok1.ActivationID, tok2.ActivationID)

			rest, err := d.stopWithLine(t, "STOP\n")
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("SID_SAVED %d\n", tc.sid.Int64()), rest)
		})
	}
}

func TestSIDJourneyEndToEndRejected(t *testing.T) {
	t.Parallel()

	d := startSIDJourneyServer(t, startup.ServerID(1), journeyRuntimeWithSID)
	cc := dialSIDJourney(t, d.addr)

	// Valid UID/OID (1114368), color (blue), Gate status (1), and canonical SID=7
	// must be rejected by target server 1's formal TunnelService with zero writes.
	stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, 7)
	require.NoError(t, err)
	_, err = stream.Recv()
	st, ok := status.FromError(err)
	require.True(t, ok)
	require.Equal(t, codes.PermissionDenied, st.Code())
	require.Equal(t, sidMismatchRejectionMessage, st.Message())

	rest, err := d.stopWithLine(t, "STOP\n")
	require.NoError(t, err)
	require.Equal(t, "SID_REJECTED 1\n", rest)
}

func TestSIDJourneyNegativeCases(t *testing.T) {
	t.Parallel()

	t.Run("no_activity_before_stop", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
		assertNoSIDMarker(t, rest)
	})

	t.Run("only_one_activation", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 7, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)
		runVisit1(t, cc, d.bootID, 7)

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "玩家独立激活次数不符，期望 2，实际 1")
		assertNoSIDMarker(t, rest)
	})

	t.Run("three_activations", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 7, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)
		runVisit1(t, cc, d.bootID, 7)
		runVisit2(t, cc, d.bootID, 7, false)

		stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, 7)
		require.NoError(t, err)
		b := bindSIDTunnel(t, stream, sidDemoUID, "sess-visit-3")
		var loginResp climsg.SCLogin
		sendSIDCommand(t, stream, b, 1, climod.ModuleID_User, int32(cliseq.UserSeq_Login), "cmd-login-3", &climsg.CSLogin{}, &loginResp)
		require.NoError(t, stream.CloseSend())
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "玩家独立激活次数不符，期望 2，实际 3")
		assertNoSIDMarker(t, rest)
	})

	t.Run("wrong_name", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 7, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)

		_, err := execVisit1(t, cc, d.bootID, 7, "Other73")
		require.Equal(t, codes.Unknown, status.Code(err))
		require.ErrorContains(t, err, "第 1 次释放后的持久化身份、SID、昵称或版本不符")

		_, err = execVisit2(t, cc, d.bootID, 7, "Other73", false)
		require.Equal(t, codes.Unknown, status.Code(err))
		require.ErrorContains(t, err, "第 2 次释放后的持久化身份、SID、昵称或版本不符")

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "第 1 次释放后的持久化身份、SID、昵称或版本不符")
		assertNoSIDMarker(t, rest)
	})

	t.Run("wrong_uid_cannot_spoof_rejected", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)

		stream, err := openSIDTunnel(t.Context(), cc, demoUID, 1)
		require.NoError(t, err)
		require.NoError(t, stream.Send(&intra.TunnelRequest{
			Obj:      demoUID,
			Envelope: ownership.Binding(demoUID, "wrong-uid", ownership.Token{}),
		}))
		_, err = stream.Recv()
		require.Equal(t, codes.Unknown, status.Code(err))
		require.ErrorContains(t, err, ownership.ErrMissing.Error())

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
		assertNoSIDMarker(t, rest)
	})

	t.Run("probe_stream_cannot_spoof_rejected", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)

		md := metadata.Pairs(
			xcontext.CtxStatus, "1",
			xcontext.CtxColor, demoColor,
			sidProbeHeader, "dev/roma.player.service/blue/n1/1",
		)
		stream, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(t.Context(), md))
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.ErrorContains(t, err, "invalid probe context")

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
		assertNoSIDMarker(t, rest)
	})

	for _, tc := range []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "eof_before_stop", input: "", wantErr: "stdin closed before STOP"},
		{name: "missing_lf", input: "STOP", wantErr: "unterminated stdin control line"},
		{name: "crlf", input: "STOP\r\n", wantErr: "unexpected stdin control line, want STOP"},
		{name: "wrong_command", input: "QUIT\n", wantErr: "unexpected stdin control line, want STOP"},
		{name: "trailing_space", input: "STOP \n", wantErr: "unexpected stdin control line, want STOP"},
		{name: "oversized_line", input: strings.Repeat("A", 128) + "\n", wantErr: "unterminated stdin control line"},
	} {
		t.Run("stdin_"+tc.name, func(t *testing.T) {
			t.Parallel()
			d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
			cc := dialSIDJourney(t, d.addr)
			stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, 7)
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, codes.PermissionDenied, status.Code(err))

			rest, err := d.stopWithLine(t, tc.input)
			require.ErrorContains(t, err, tc.wantErr)
			assertNoSIDMarker(t, rest)
		})
	}
}

func TestSIDJourneyWrongRejectionSpoofCases(t *testing.T) {
	t.Parallel()

	t.Run("invalid_argument_bad_bind_cannot_spoof_rejected", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)

		stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, 1)
		require.NoError(t, err)
		require.NoError(t, stream.Send(&intra.TunnelRequest{Obj: 0}))
		_, err = stream.Recv()
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
		assertNoSIDMarker(t, rest)
	})

	t.Run("wrong_target_server_7_cannot_spoof_rejected", func(t *testing.T) {
		t.Parallel()
		d := startSIDJourneyServer(t, 7, journeyRuntimeWithSID)
		cc := dialSIDJourney(t, d.addr)

		stream, err := openSIDTunnel(t.Context(), cc, sidDemoUID, 1)
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		rest, err := d.stopWithLine(t, "STOP\n")
		require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
		assertNoSIDMarker(t, rest)
	})

	uidStr := strconv.FormatInt(sidDemoUID, 10)
	badMetadataCases := []struct {
		name     string
		md       metadata.MD
		wantCode codes.Code
	}{
		{
			name: "wrong_client_sid_2",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "2",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "missing_sid",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor,
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "non_canonical_sid_07",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "07",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "duplicate_sid_7",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor,
				xcontext.CtxSID, "7", xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "wrong_color",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, "green", xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "duplicate_color",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxColor, demoColor,
				xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "wrong_gate_status",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "2", xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "duplicate_gate_status",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxStatus, "1",
				xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "wrong_uid_with_sid_7",
			md: metadata.Pairs(
				xcontext.CtxUID, strconv.FormatInt(demoUID, 10),
				xcontext.CtxOID, strconv.FormatInt(demoUID, 10),
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "mismatched_oid_with_sid_7",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr,
				xcontext.CtxOID, strconv.FormatInt(demoUID, 10),
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "duplicate_uid_with_sid_7",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxUID, uidStr,
				xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
			),
			wantCode: codes.PermissionDenied,
		},
		{
			name: "probe_header_with_sid_7_identity",
			md: metadata.Pairs(
				xcontext.CtxUID, uidStr, xcontext.CtxOID, uidStr,
				xcontext.CtxStatus, "1", xcontext.CtxColor, demoColor, xcontext.CtxSID, "7",
				sidProbeHeader, "dev/roma.player.service/blue/n1/1",
			),
			wantCode: codes.FailedPrecondition,
		},
	}

	for _, tc := range badMetadataCases {
		t.Run("reject_spoof_"+tc.name, func(t *testing.T) {
			t.Parallel()
			d := startSIDJourneyServer(t, 1, journeyRuntimeWithSID)
			cc := dialSIDJourney(t, d.addr)

			stream, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(t.Context(), tc.md))
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, tc.wantCode, status.Code(err))

			rest, err := d.stopWithLine(t, "STOP\n")
			require.ErrorContains(t, err, "未观测到玩家存档或下游拒绝")
			assertNoSIDMarker(t, rest)
		})
	}
}

func seedSIDRepo(t *testing.T, bootID string) (*memoryUserRepo, repoSnapshot) {
	t.Helper()
	node := newLocalNode(bootID)
	repo := newMemoryUserRepoForUID(sidDemoUID, node, false)
	mgr, _ := journeyRuntimeWithSID(repo, startup.ServerID(7))
	ctx := xcontext.AppendToServerContext(
		t.Context(),
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxOID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxColor, demoColor,
		xcontext.CtxSID, "7",
	)
	s, err := mgr.Connect(ctx, sidDemoUID, core.NewResponser(discardSend))
	require.NoError(t, err)
	require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		u.Basic().Name = sidDemoName
		c.Changed()
		return nil
	}))
	s.Close()
	require.NoError(t, mgr.Stop(t.Context()))
	return repo, repo.Snapshot()
}

func TestSIDVerifyInvariants(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())

	repo, realSnap := seedSIDRepo(t, "boot-inv")
	require.NoError(t, checkSIDSavedDoc(repo, startup.ServerID(7), realSnap))
	require.Error(t, checkSIDSavedDoc(repo, startup.ServerID(1), realSnap))

	tok1 := ownership.Token{Epoch: 1, BootID: "boot-inv", ActivationID: "act-1"}
	tok2 := ownership.Token{Epoch: 2, BootID: "boot-inv", ActivationID: "act-2"}
	snap1 := repoSnapshot{
		acquires: 1, saves: realSnap.saves, releases: 1, version: realSnap.version,
		lastToken: tok1, releaseToken: tok1, exists: true,
	}
	snap2 := repoSnapshot{
		acquires: 2, saves: realSnap.saves, releases: 2, version: realSnap.version,
		lastToken: tok2, releaseToken: tok2, exists: true,
	}
	require.NoError(t, checkSIDActivation(repo, startup.ServerID(7), snap1, snap2))

	// Check activation snapshot mutations against the immutable seeded repo.
	for _, tc := range []struct {
		name   string
		mutate func(*repoSnapshot)
	}{
		{name: "still_held", mutate: func(s *repoSnapshot) { s.held = true }},
		{name: "unreleased", mutate: func(s *repoSnapshot) { s.releases = 1 }},
		{
			name: "same_activation_id",
			mutate: func(s *repoSnapshot) {
				reused := tok1.ActivationID
				s.lastToken.ActivationID = reused
				s.releaseToken = s.lastToken
			},
		},
		{name: "wrong_epoch", mutate: func(s *repoSnapshot) { s.lastToken.Epoch = 1; s.releaseToken = s.lastToken }},
		{name: "version_mismatch", mutate: func(s *repoSnapshot) { s.version = realSnap.version + 1 }},
		{name: "release_token_mismatch", mutate: func(s *repoSnapshot) { s.releaseToken = tok1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bad := snap2
			tc.mutate(&bad)
			require.Error(t, checkSIDActivation(repo, startup.ServerID(7), snap1, bad))
		})
	}

	t.Run("initializing_true_rejected", func(t *testing.T) {
		t.Parallel()
		initRepo, snap := seedSIDRepo(t, "boot-init")
		initRepo.mu.Lock()
		initRepo.doc["initializing"] = true
		initRepo.mu.Unlock()
		require.Error(t, checkSIDSavedDoc(initRepo, startup.ServerID(7), snap))
	})

	t.Run("retired_node_rejected", func(t *testing.T) {
		t.Parallel()
		retiredNode := newLocalNode("retired")
		retiredNode.Retire()
		srv := newSIDJourneyServer(startup.ServerID(1), newMemoryUserRepoForUID(sidDemoUID, retiredNode, false), journeyRuntimeWithSID)
		srv.rejected = 1
		_, err := srv.verify()
		require.Error(t, err)
	})

	t.Run("recorded_error_rejected", func(t *testing.T) {
		t.Parallel()
		srv := newSIDJourneyServer(startup.ServerID(1), newMemoryUserRepoForUID(sidDemoUID, newLocalNode("ok"), false), journeyRuntimeWithSID)
		srv.rejected = 1
		srv.recordErr(errors.New("drain boom"))
		_, err := srv.verify()
		require.ErrorContains(t, err, "drain boom")
	})

	t.Run("invalid_sid_rejected_by_runner", func(t *testing.T) {
		t.Parallel()
		err := runSIDJourneyServer(t.Context(), startup.ServerID(0), strings.NewReader("STOP\n"), io.Discard, journeyRuntimeWithSID)
		require.ErrorIs(t, err, startup.ErrInvalidServerID)
	})

	t.Run("wrong_sid_rejection_matcher_requires_exact_status_reason_and_identity", func(t *testing.T) {
		t.Parallel()
		uidStr := strconv.FormatInt(sidDemoUID, 10)
		goodCtx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			xcontext.CtxUID, uidStr,
			xcontext.CtxOID, uidStr,
			xcontext.CtxStatus, "1",
			xcontext.CtxColor, demoColor,
			xcontext.CtxSID, "7",
		))
		exactErr := status.Error(codes.PermissionDenied, sidMismatchRejectionMessage)
		require.True(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), exactErr))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(7), exactErr))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), nil))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), status.Error(codes.InvalidArgument, sidMismatchRejectionMessage)))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), status.Error(codes.PermissionDenied, "invalid player gate identity")))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), status.Error(codes.PermissionDenied, "other denied")))
		require.False(t, isExpectedWrongSIDRejection(goodCtx, startup.ServerID(1), status.Error(codes.FailedPrecondition, "invalid probe context")))
	})
}

func TestSIDJourneyCLI(t *testing.T) {
	t.Parallel()
	if os.Getenv("ROMA_TEST_SID_JOURNEY_ENTRY") == "1" {
		os.Args = []string{"roma-player", "--sid-journey"}
		main()
		os.Exit(0)
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(dir, "roma-player")
	require.NoError(t, os.Link(exe, bin))
	catalog := filepath.Join(dir, "catalog")

	baseEnv := func(extra ...string) []string {
		env := make([]string, 0, len(os.Environ())+len(extra)+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, startup.EnvServerID+"=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, "ROMA_TEST_SID_JOURNEY_ENTRY=1")
		return append(env, extra...)
	}

	newCLICmd := func(ctx context.Context, extra ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSIDJourneyCLI$") //nolint:gosec // re-exec current test binary
		cmd.Env = baseEnv(extra...)
		return cmd
	}

	// Missing catalog must fail without stdout or panic.
	{
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := newCLICmd(ctx, startup.EnvServerID+"=7")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		require.Error(t, err)
		require.Empty(t, stdout.String())
		require.NotContains(t, stderr.String(), "panic:")
	}

	require.NoError(t, os.CopyFS(catalog, os.DirFS(sourceCatalog)))

	// Invalid PANTHEON_SID values must fail startup with empty stdout.
	for _, bad := range []string{"", "0", "01", "-1", "+7", " 7", "abc", "9223372036854775808"} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := newCLICmd(ctx, startup.EnvServerID+"="+bad)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		cancel()
		require.Error(t, err, "bad PANTHEON_SID=%q", bad)
		require.Empty(t, stdout.String(), "bad PANTHEON_SID=%q", bad)
		require.NotContains(t, stderr.String(), "panic:")
	}

	// Extra arguments must fail with empty stdout.
	{
		var stdout bytes.Buffer
		err := run(t.Context(), []string{"--sid-journey", "extra"}, strings.NewReader(""), &stdout, io.Discard)
		require.Error(t, err)
		require.Empty(t, stdout.String())
	}

	// End-to-end CLI with PANTHEON_SID=7 -> SID_SAVED 7.
	t.Run("cli_saved_sid_7", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		cmd := newCLICmd(ctx, startup.EnvServerID+"=7")
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err := cmd.StdoutPipe()
		require.NoError(t, err)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		require.NoError(t, cmd.Start())
		br := bufio.NewReader(stdout)
		ready, err := br.ReadString('\n')
		if err != nil {
			cancel()
			_ = cmd.Wait()
			t.Fatalf("read READY: %v (stderr=%s)", err, stderr.String())
		}
		fields := strings.Fields(ready)
		require.Len(t, fields, 3)
		require.Equal(t, "READY", fields[0])

		cc := dialSIDJourney(t, fields[1])
		tok1 := runVisit1(t, cc, fields[2], 7)
		tok2 := runVisit2(t, cc, fields[2], 7, false)
		require.NotEqual(t, tok1.ActivationID, tok2.ActivationID)

		_, err = io.WriteString(stdin, "STOP\n")
		require.NoError(t, err)
		require.NoError(t, stdin.Close())

		rest, err := io.ReadAll(br)
		require.NoError(t, err)
		waitErr := cmd.Wait()
		require.NoError(t, waitErr, "stderr=%s", stderr.String())
		require.Equal(t, "SID_SAVED 7\n", string(rest))
	})

	// End-to-end CLI with unset PANTHEON_SID (defaults to 1) and explicit 1 ->
	// real wrong-SID (CtxSID=7) rejected by formal TunnelService -> SID_REJECTED 1.
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{name: "cli_unset_defaults_1", extra: nil},
		{name: "cli_explicit_1", extra: []string{startup.EnvServerID + "=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			cmd := newCLICmd(ctx, tc.extra...)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			require.NoError(t, cmd.Start())
			br := bufio.NewReader(stdout)
			ready, err := br.ReadString('\n')
			if err != nil {
				cancel()
				_ = cmd.Wait()
				t.Fatalf("read READY: %v (stderr=%s)", err, stderr.String())
			}
			fields := strings.Fields(ready)
			require.Len(t, fields, 3)
			require.Equal(t, "READY", fields[0])

			cc := dialSIDJourney(t, fields[1])
			stream, err := openSIDTunnel(ctx, cc, sidDemoUID, 7)
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, codes.PermissionDenied, status.Code(err))

			_, err = io.WriteString(stdin, "STOP\n")
			require.NoError(t, err)
			require.NoError(t, stdin.Close())

			rest, err := io.ReadAll(br)
			require.NoError(t, err)
			waitErr := cmd.Wait()
			require.NoError(t, waitErr, "stderr=%s", stderr.String())
			require.Equal(t, fmt.Sprintf("SID_REJECTED %d\n", startup.DefaultServerID), string(rest))
		})
	}
}
