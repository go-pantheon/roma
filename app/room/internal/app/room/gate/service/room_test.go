package service_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/service"
	tunnels "github.com/go-pantheon/roma/app/room/internal/intra/service"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/gen/app/codec"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestMain(m *testing.M) {
	profile.Init("roma.room.service", "dev", "blue", 0, "", "")
	m.Run()
}

type directory struct {
	mu    sync.Mutex
	s     space.State
	token ownership.Token
	epoch int64
}

func (d *directory) Load(_ context.Context, id int64) (space.State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.s.ID != id {
		return space.State{}, space.ErrMissing
	}
	return d.s, nil
}

type testNode struct{}

func (*testNode) BootID() string                              { return "room-boot" }
func (*testNode) Valid() bool                                 { return true }
func (*testNode) Retire()                                     {}
func (*testNode) Alive(context.Context, string) (bool, error) { return true, nil }

func (d *directory) Acquire(_ context.Context, id int64, create bool) (ownership.Token, space.State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.s.ID != id && !create {
		return ownership.Token{}, space.State{}, ownership.ErrMissing
	}
	if d.s.Closed {
		return ownership.Token{}, d.s, ownership.ErrClosed
	}
	if d.token.BootID != "" {
		return ownership.Token{}, space.State{}, &ownership.OwnedError{BootID: d.token.BootID}
	}
	d.s.ID = id
	d.epoch++
	d.token = ownership.Token{Epoch: d.epoch, BootID: "room-boot", ActivationID: rand.Text()}
	return d.token, d.s, nil
}
func (d *directory) Valid(t ownership.Token) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return t == d.token && t.BootID != ""
}
func (d *directory) Save(_ context.Context, t ownership.Token, s space.State) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.token != t || d.s.Version != s.Version || d.s.ID != s.ID || d.s.Closed {
		return ownership.ErrFenced
	}
	s.Version++
	d.s = s
	return nil
}
func (d *directory) Release(_ context.Context, id int64, t ownership.Token, v int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.token != t || d.s.Version != v || d.s.ID != id {
		return ownership.ErrFenced
	}
	d.token = ownership.Token{}
	return nil
}
func (*directory) Project(context.Context, ownership.Token, space.State) {}

func (d *directory) List(_ context.Context, off, limit int64) ([]space.State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off != 0 || limit != 20 {
		return nil, errors.New("wrong default page")
	}
	if d.s.Version == 0 || d.s.Closed {
		return nil, nil
	}
	return []space.State{d.s}, nil
}

func TestLobbyOverRoomProtocol(t *testing.T) {
	t.Parallel()
	repo := new(directory)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	uc, drain := biz.NewRoomUseCase(repo, new(testNode))
	defer drain()
	svc := services.NewRoomServices(service.NewRoomService(uc))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	intra.RegisterTunnelServiceServer(server, tunnels.NewTunnelService(logger, svc, uc))
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	defer server.Stop()
	cc, err := grpc.NewClient("passthrough:///rooms", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cc.Close(); err != nil {
			t.Error(err)
		}
	}()
	client := intra.NewTunnelServiceClient(cc)
	type route struct{ uid, oid int64 }
	streams := map[route]intra.TunnelService_TunnelClient{}
	bindings := map[route]*bindingv1.Envelope{}
	call := func(uid int64, op seq.RoomSeq, in proto.Message) proto.Message {
		t.Helper()
		b, err := proto.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		oid := int64(72)
		if op == seq.RoomSeq_RoomList {
			oid = 1
		}
		key := route{uid, oid}
		p := &intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(op), Obj: oid, Index: 9, Data: b}
		if streams[key] == nil {
			stream, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx, xcontext.CtxUID, strconv.FormatInt(uid, 10), xcontext.CtxOID, strconv.FormatInt(oid, 10), xcontext.CtxSID, "1", xcontext.CtxStatus, "1", xcontext.CtxColor, "blue"))
			require.NoError(t, err)
			hello := ownership.Binding(uid, rand.Text(), ownership.Token{})
			require.NoError(t, stream.Send(&intra.TunnelRequest{Mod: p.Mod, Seq: p.Seq, Obj: oid, Envelope: hello}))
			ack, err := stream.Recv()
			require.NoError(t, err)
			require.True(t, ack.GetEnvelope().GetBind())
			require.Equal(t, hello.Session, ack.Envelope.Session)
			require.Equal(t, uid, ack.Envelope.Uid)
			require.Equal(t, oid, ack.Obj)
			if oid == 1 {
				require.Zero(t, ownership.TokenOf(ack.Envelope))
			} else {
				require.Equal(t, "room-boot", ack.Envelope.BootId)
				require.EqualValues(t, 1, ack.Envelope.Epoch)
				require.NotEmpty(t, ack.Envelope.ActivationId)
			}
			streams[key] = stream
			bindings[key] = ack.Envelope
		}
		p.Envelope = ownership.Reply(bindings[key])
		p.Envelope.CommandId = rand.Text()
		p.Envelope.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
		require.NoError(t, err)
		digest := sha256.Sum256(raw)
		p.Envelope.Digest = digest[:]
		require.NoError(t, streams[key].Send(p))
		resp, err := streams[key].Recv()
		require.NoError(t, err)
		require.True(t, proto.Equal(ownership.Reply(p.Envelope), resp.Envelope))
		if resp.GetIndex() != 9 || resp.GetObj() != oid || resp.GetSeq() != int32(op) {
			t.Fatal("incorrect response routing")
		}
		out, err := codec.UnmarshalSCRoom(int32(op), resp.GetData())
		if err != nil {
			t.Fatal(err)
		}
		code := out.ProtoReflect().Descriptor().Fields().ByName("code")
		if out.ProtoReflect().Get(code).Enum() != 1 {
			t.Fatalf("%v failed: %v", op, out)
		}
		return out
	}
	list := func() []*msg.RoomBasicProto {
		return call(2, seq.RoomSeq_RoomList, &msg.CSRoomList{}).(*msg.SCRoomList).Rooms
	}
	if len(list()) != 0 {
		t.Fatal("read created room")
	}
	call(1, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4})
	if rooms := list(); len(rooms) != 1 || rooms[0].Id != 72 || rooms[0].Creator.Id != "1" {
		t.Fatal(rooms)
	}
	joinCtx := xcontext.AppendToServerContext(ctx, xcontext.CtxUID, "2", xcontext.CtxOID, "72")
	binding, err := uc.Bind(joinCtx, false, false)
	require.NoError(t, err)
	defer binding.Close()
	joinCtx = binding.Context(joinCtx)
	room, err := svc.Room.RoomDetail(joinCtx, &msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	require.EqualValues(t, 72, room.GetRoom().GetBasic().GetId())
	_, err = svc.Room.RequestToJoinRoom(joinCtx, &msg.CSRequestToJoinRoom{RoomId: 73})
	require.ErrorIs(t, err, space.ErrInvalid)
	call(2, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{RoomId: 72})
	call(1, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: 2})
	call(1, seq.RoomSeq_InviteToJoinRoom, &msg.CSInviteToJoinRoom{UserId: 3})
	detail := call(2, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: 72}).(*msg.SCRoomDetail)
	if len(detail.Room.Members) != 2 || len(detail.Room.Invitees) != 0 {
		t.Fatal(detail)
	}
	call(3, seq.RoomSeq_AgreeToInviteJoinRoom, &msg.CSAgreeToInviteJoinRoom{RoomId: 72})
	call(1, seq.RoomSeq_KickUserFromRoom, &msg.CSKickUserFromRoom{UserId: 3})
	call(2, seq.RoomSeq_LeaveRoom, &msg.CSLeaveRoom{RoomId: 72})
	call(1, seq.RoomSeq_CloseRoom, &msg.CSCloseRoom{RoomId: 72})
	if len(list()) != 0 {
		t.Fatal("closed room listed")
	}
}

func TestStopRejectsExistingSessionAndDrains(t *testing.T) {
	t.Parallel()
	repo := new(directory)
	uc, cleanup := biz.NewRoomUseCase(repo, new(testNode))
	defer cleanup()
	session := func(uid, oid string) context.Context {
		return xcontext.TransferToServerContext(metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxUID, uid, xcontext.CtxOID, oid)))
	}
	create := space.Command{Action: space.Create, Kind: 1}
	if _, err := uc.Execute(session("1", "73"), create); !errors.Is(err, space.ErrInvalid) {
		t.Fatal("unbound command", err)
	}
	bound := func(uid string, create bool) context.Context {
		ctx := session(uid, "72")
		b, err := uc.Bind(ctx, false, create)
		require.NoError(t, err)
		t.Cleanup(b.Close)
		return b.Context(ctx)
	}
	user := bound("1", true)
	if _, err := uc.Execute(user, create); err != nil {
		t.Fatal(err)
	}
	if _, err := uc.Execute(bound("2", false), space.Command{Action: space.Request}); err != nil {
		t.Fatal(err)
	}
	uc.Drain()
	if _, err := uc.Execute(user, space.Command{Action: space.Close}); !errors.Is(err, actor.ErrStopped) {
		t.Fatal("old stream admitted", err)
	}
	s, err := repo.Load(t.Context(), 72)
	if err != nil || s.Closed || len(s.Requests) != 1 || s.Requests[0] != 2 {
		t.Fatal(s, err)
	}
}
