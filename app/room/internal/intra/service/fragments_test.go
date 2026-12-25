package service

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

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

func TestTunnelFragmentStreams(t *testing.T) {
	t.Parallel()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	intra.RegisterTunnelServiceServer(server, NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{})))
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
	for i, oid := range []string{"172", "173"} {
		streams[i], err = client.Tunnel(metadata.AppendToOutgoingContext(ctx, xcontext.CtxUID, "2", xcontext.CtxOID, oid, xcontext.CtxStatus, "1"))
		require.NoError(t, err)
	}
	for j := range 3 {
		for i, s := range streams {
			require.NoError(t, s.Send(detailFragments(t, 172+int64(i))[j]))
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
}

func (s *fragmentStream) Context() context.Context {
	return xcontext.AppendToServerContext(context.Background(), xcontext.CtxUID, "2", xcontext.CtxOID, "72", xcontext.CtxStatus, "1")
}
func (s *fragmentStream) Recv() (*intra.TunnelRequest, error) {
	if len(s.parts) == 0 {
		return nil, io.EOF
	}
	p := s.parts[0]
	s.parts = s.parts[1:]
	return p, nil
}
func (s *fragmentStream) Send(*intra.TunnelResponse) error { s.sent++; return nil }

func TestTunnelRejectsMixedFragments(t *testing.T) {
	t.Parallel()
	svc := NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{}))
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
		s := &fragmentStream{parts: parts}
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)), name)
		require.Zero(t, s.sent, name)
	}
}

func TestTunnelFragmentLimits(t *testing.T) {
	t.Parallel()
	svc := NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{}))
	parts := detailFragments(t, 72)
	for _, bad := range [][]*intra.TunnelRequest{
		parts[:1], parts[1:],
		{{Obj: 72, FragCount: 2}},
		{{Obj: 72, FragId: 1, FragCount: 1, Data: []byte{1}}},
		{{Obj: 72, FragId: 1, FragCount: -1, Data: []byte{1}}},
		{{Obj: 72, FragId: 1, FragCount: 2, FragIndex: -1, Data: []byte{1}}},
	} {
		s := &fragmentStream{parts: bad}
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
	}
	parts[0].Data = make([]byte, 4<<20)
	for _, large := range [][]*intra.TunnelRequest{parts, {{Obj: 72, FragId: 1, FragCount: 257, Data: []byte{1}}}} {
		s := &fragmentStream{parts: large}
		require.Equal(t, codes.ResourceExhausted, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
	}
}

func TestTunnelResumesAfterLastFragment(t *testing.T) {
	t.Parallel()
	svc := NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), services.NewRoomServices(detailServer{}))
	parts := detailFragments(t, 72)
	plain := proto.CloneOf(parts[0])
	plain.FragCount, plain.FragId, plain.Index = 0, 0, 11
	plain.Data = append(plain.Data, parts[1].Data...)
	s := &fragmentStream{parts: append(parts, plain)}
	require.NoError(t, svc.Tunnel(s))
	require.Equal(t, 2, s.sent)
}
