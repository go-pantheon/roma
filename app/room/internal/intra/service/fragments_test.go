package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestMain(m *testing.M) {
	profile.Init("roma.room.service", "dev", "green", 0, "", "")
	m.Run()
}

type detailServer struct {
	msg.UnimplementedRoomServiceServer
}

func (detailServer) RoomDetail(_ context.Context, req *msg.CSRoomDetail) (*msg.SCRoomDetail, error) {
	return &msg.SCRoomDetail{Room: &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: req.RoomId}}}, nil
}

func detailFragments(t *testing.T, id int64) []*intra.TunnelRequest {
	t.Helper()
	data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: id})
	require.NoError(t, err)
	parts := make([]*intra.TunnelRequest, len(data))
	for i, b := range data {
		parts[i] = &intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: id, Index: 9 + int32(i), ConnId: 5, FragId: 12, FragCount: int32(len(data)), FragIndex: int32(i), Data: []byte{b}}
	}
	return parts
}

type frameRepo struct{ acquireErr error }

func (frameRepo) BootID() string                              { return "node" }
func (frameRepo) Retire()                                     {}
func (frameRepo) Alive(context.Context, string) (bool, error) { return true, nil }

type frameNode struct{ frameRepo }

func (frameNode) Valid() bool                  { return true }
func (frameRepo) Valid(t ownership.Token) bool { return t.BootID == "node" }
func (r frameRepo) Acquire(_ context.Context, id int64, _ bool) (ownership.Token, space.State, error) {
	return frameToken(id), space.New(id, 2, 1, 123), r.acquireErr
}
func (frameRepo) Release(context.Context, int64, ownership.Token, int64) error { return nil }
func (frameRepo) Save(context.Context, ownership.Token, space.State) error     { panic("unexpected save") }
func (frameRepo) Project(context.Context, ownership.Token, space.State)        {}
func (frameRepo) List(context.Context, int64, int64) ([]space.State, error)    { panic("unexpected list") }

func testTunnel(t *testing.T, err error) intra.TunnelServiceServer {
	t.Helper()
	uc, drain := biz.NewRoomUseCase(frameRepo{err}, frameNode{})
	t.Cleanup(drain)
	return NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{}), uc)
}

func frameToken(id int64) ownership.Token {
	return ownership.Token{Epoch: 2, BootID: "node", ActivationID: strconv.FormatInt(id, 10)}
}

func hello(id int64) *intra.TunnelRequest {
	return &intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: id, Envelope: ownership.Binding(2, rand.Text(), ownership.Token{})}
}

func signFrame(t *testing.T, p *intra.TunnelRequest, b *bindingv1.Envelope) {
	t.Helper()
	p.Envelope = ownership.Reply(b)
	p.Envelope.CommandId = rand.Text()
	p.Envelope.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	p.Envelope.Digest = digest[:]
}

func TestTunnelFragmentStreams(t *testing.T) {
	t.Parallel()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	intra.RegisterTunnelServiceServer(server, testTunnel(t, nil))
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Error(err)
		}
	}()
	defer server.Stop()
	cc, err := grpc.NewClient("passthrough:///rooms", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := intra.NewTunnelServiceClient(cc)
	streams := make([]intra.TunnelService_TunnelClient, 2)
	var bindings [2]*bindingv1.Envelope
	var first [2]string
	for i, oid := range []string{"172", "173"} {
		streams[i], err = client.Tunnel(metadata.NewOutgoingContext(ctx, gateMetadata(oid)))
		require.NoError(t, err)
		require.NoError(t, streams[i].Send(hello(172+int64(i))))
		ack, err := streams[i].Recv()
		require.NoError(t, err)
		bindings[i] = ack.Envelope
		require.Equal(t, frameToken(172+int64(i)), ownership.TokenOf(bindings[i]))
	}
	for j := range 3 {
		for i, s := range streams {
			p := detailFragments(t, 172+int64(i))[j]
			signFrame(t, p, bindings[i])
			if j == 0 {
				first[i] = p.Envelope.CommandId
			}
			require.NoError(t, s.Send(p))
		}
	}
	for i, s := range streams {
		require.NoError(t, s.CloseSend())
		out, err := s.Recv()
		require.NoError(t, err)
		require.EqualValues(t, seq.RoomSeq_RoomDetail, out.Seq)
		require.EqualValues(t, 9, out.Index)
		require.EqualValues(t, 5, out.ConnId)
		require.Zero(t, out.FragId)
		require.Equal(t, first[i], out.Envelope.CommandId)
		require.Equal(t, bindings[i].Session, out.Envelope.Session)
		detail := new(msg.SCRoomDetail)
		require.NoError(t, proto.Unmarshal(out.Data, detail))
		require.Equal(t, 172+int64(i), detail.GetRoom().GetBasic().GetId())
		_, err = s.Recv()
		require.ErrorIs(t, err, io.EOF)
	}
}

type fragmentStream struct {
	intra.TunnelService_TunnelServer
	parts []*intra.TunnelRequest
	sent  int
	ack   *bindingv1.Envelope
	md    metadata.MD
}

func gateMetadata(oid string) metadata.MD {
	return metadata.Pairs(xcontext.CtxUID, "2", xcontext.CtxOID, oid, xcontext.CtxSID, "1", xcontext.CtxStatus, "1", xcontext.CtxColor, "green")
}

func (s *fragmentStream) Context() context.Context {
	md := s.md
	if md == nil {
		md = gateMetadata("72")
	}
	return metadata.NewIncomingContext(context.Background(), md)
}
func (s *fragmentStream) Recv() (*intra.TunnelRequest, error) {
	if len(s.parts) == 0 {
		return nil, io.EOF
	}
	p := s.parts[0]
	s.parts = s.parts[1:]
	return p, nil
}
func (s *fragmentStream) Send(p *intra.TunnelResponse) error {
	if p.GetEnvelope().GetBind() {
		s.ack = p.Envelope
	} else {
		s.sent++
	}
	return nil
}

func signedStream(t *testing.T, parts []*intra.TunnelRequest) *fragmentStream {
	t.Helper()
	h := hello(72)
	b := ownership.Binding(2, h.Envelope.Session, frameToken(72))
	for _, p := range parts {
		if p.Mod == 0 {
			p.Mod = h.Mod
			p.Seq = h.Seq
		}
		signFrame(t, p, b)
	}
	return &fragmentStream{parts: append([]*intra.TunnelRequest{h}, parts...)}
}

func TestTunnelRejectsMixedFragments(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	for name, change := range map[string]func(*intra.TunnelRequest){
		"connection": func(p *intra.TunnelRequest) { p.ConnId++ },
		"id":         func(p *intra.TunnelRequest) { p.FragId++ },
		"count":      func(p *intra.TunnelRequest) { p.FragCount++ },
		"duplicate":  func(p *intra.TunnelRequest) { p.FragIndex-- },
		"gap":        func(p *intra.TunnelRequest) { p.FragIndex++ },
		"mod":        func(p *intra.TunnelRequest) { p.Mod++ },
		"seq":        func(p *intra.TunnelRequest) { p.Seq++ },
		"obj":        func(p *intra.TunnelRequest) { p.Obj++ },
		"version":    func(p *intra.TunnelRequest) { p.DataVersion++ },
		"index":      func(p *intra.TunnelRequest) { p.Index-- },
		"skip":       func(p *intra.TunnelRequest) { p.Index++ },
		"plain":      func(p *intra.TunnelRequest) { p.FragId, p.FragCount, p.FragIndex = 0, 0, 0 },
	} {
		parts := detailFragments(t, 72)
		change(parts[1])
		s := signedStream(t, parts)
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)), name)
		require.Zero(t, s.sent, name)
	}
}

func TestTunnelFragmentLimits(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	parts := detailFragments(t, 72)
	for _, bad := range [][]*intra.TunnelRequest{
		parts[:1], parts[1:],
		{{Obj: 72, FragCount: 2}},
		{{Obj: 72, FragId: 1, FragCount: 1, Data: []byte{1}}},
		{{Obj: 72, FragId: 1, FragCount: -1, Data: []byte{1}}},
		{{Obj: 72, FragId: 1, FragCount: 2, FragIndex: -1, Data: []byte{1}}},
	} {
		s := signedStream(t, bad)
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
	}
	parts[0].Data = make([]byte, 4<<20)
	for _, large := range [][]*intra.TunnelRequest{parts, {{Obj: 72, FragId: 1, FragCount: 257, Data: []byte{1}}}} {
		s := signedStream(t, large)
		require.Equal(t, codes.ResourceExhausted, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
	}
}

func TestTunnelResumesAfterLastFragment(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	parts := detailFragments(t, 72)
	plain := proto.CloneOf(parts[0])
	plain.FragCount, plain.FragId, plain.Index = 0, 0, 11
	plain.Data = append(plain.Data, parts[1].Data...)
	s := signedStream(t, append(parts, plain))
	require.NoError(t, svc.Tunnel(s))
	require.Equal(t, 2, s.sent)
}

func TestRoomTunnelRejectsInvalidColorBeforeBind(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	for name, change := range map[string]func(metadata.MD){
		"cross-color": func(md metadata.MD) { md.Set(xcontext.CtxColor, "blue") },
		"empty":       func(md metadata.MD) { md.Set(xcontext.CtxColor, "") },
		"missing":     func(md metadata.MD) { md.Delete(xcontext.CtxColor) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			md := gateMetadata("72")
			change(md)
			stream := &fragmentStream{md: md, parts: []*intra.TunnelRequest{hello(72)}}
			require.Equal(t, codes.PermissionDenied, status.Code(svc.Tunnel(stream)))
			require.Len(t, stream.parts, 1)
			require.Nil(t, stream.ack)
			require.Zero(t, stream.sent)
		})
	}
}

func TestRoomBindAndRedirect(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, &ownership.OwnedError{BootID: "winner"})
	for _, alter := range []func(*intra.TunnelRequest){
		func(p *intra.TunnelRequest) { p.Envelope = nil },
		func(p *intra.TunnelRequest) { p.Envelope.Uid++ },
		func(p *intra.TunnelRequest) { p.Envelope.Epoch++ },
		func(p *intra.TunnelRequest) { p.Envelope.Bind = false },
		func(p *intra.TunnelRequest) { p.Envelope.Session = "" },
		func(p *intra.TunnelRequest) { p.Obj++ },
		func(p *intra.TunnelRequest) { p.Data = []byte{1} },
		func(p *intra.TunnelRequest) { p.Seq = int32(seq.RoomSeq_RoomList) },
	} {
		h := hello(72)
		alter(h)
		stream := &fragmentStream{parts: []*intra.TunnelRequest{h}}
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(stream)))
		require.Nil(t, stream.ack)
	}
	s := signedStream(t, detailFragments(t, 72))
	require.NoError(t, svc.Tunnel(s))
	require.Equal(t, "winner", s.ack.RedirectBoot)
	require.Zero(t, ownership.TokenOf(s.ack))
	require.Zero(t, s.sent)
	require.Len(t, s.parts, 2)
}

func TestRoomDuplicateAcrossStreamsAndTamperedFragment(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	s := signedStream(t, detailFragments(t, 72))
	replay := new(fragmentStream)
	for _, p := range s.parts {
		replay.parts = append(replay.parts, proto.CloneOf(p))
	}
	require.NoError(t, svc.Tunnel(s))
	require.Equal(t, 1, s.sent)
	require.Equal(t, codes.AlreadyExists, status.Code(svc.Tunnel(replay)))
	require.Zero(t, replay.sent)
	for _, alter := range []func(*intra.TunnelRequest){
		func(p *intra.TunnelRequest) { p.Envelope.Session = rand.Text() },
		func(p *intra.TunnelRequest) { p.Envelope.Epoch++ },
		func(p *intra.TunnelRequest) { p.Data[0]++ },
		func(p *intra.TunnelRequest) { p.Envelope.Digest = nil },
	} {
		stream := signedStream(t, detailFragments(t, 72))
		alter(stream.parts[2])
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(stream)))
		require.Zero(t, stream.sent)
	}
}

func TestListBindingCannotMutateRoomOne(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	h := hello(1)
	h.Seq = int32(seq.RoomSeq_RoomList)
	cmd := &intra.TunnelRequest{Mod: h.Mod, Obj: 1, Seq: int32(seq.RoomSeq_CreateRoom)}
	signFrame(t, cmd, h.Envelope)
	s := &fragmentStream{parts: []*intra.TunnelRequest{h, cmd}, md: gateMetadata("1")}
	require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)))
	require.NotNil(t, s.ack)
	require.Zero(t, ownership.TokenOf(s.ack))
	require.Zero(t, s.sent)
}
