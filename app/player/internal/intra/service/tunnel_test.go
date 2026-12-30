package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	usersvc "github.com/go-pantheon/roma/app/player/internal/app/user/gate/service"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type gateStore struct {
	acquired atomic.Int32
	retired  atomic.Bool
	redirect bool
	saved    atomic.Int64
}

func (*gateStore) BootID() string                                { return "boot" }
func (g *gateStore) Valid() bool                                 { return !g.retired.Load() }
func (g *gateStore) Alive(context.Context, string) (bool, error) { return g.Valid(), nil }
func (g *gateStore) Retire()                                     { g.retired.Store(true) }

type userStore struct{ g *gateStore }

func (u userStore) Valid(token ownership.Token) bool {
	return u.g.Valid() && token.BootID == u.g.BootID()
}
func (u userStore) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	u.g.acquired.Add(1)
	if u.g.redirect {
		return ownership.Token{}, nil, &ownership.OwnedError{BootID: "other"}
	}
	create["id"] = id
	raw, err := bson.Marshal(create)
	return ownership.Token{Epoch: 1, BootID: u.g.BootID(), ActivationID: "one"}, raw, err
}
func (u userStore) Save(_ context.Context, id int64, t ownership.Token, v int64, set bson.M) error {
	if id != 17 || !u.Valid(t) || set["sid"] != int64(5) || !u.g.saved.CompareAndSwap(v, v+1) {
		return ownership.ErrFenced
	}
	return nil
}
func (u userStore) Release(_ context.Context, id int64, t ownership.Token, v int64) error {
	if id != 17 || !u.Valid(t) || u.g.saved.Load() != v {
		return ownership.ErrFenced
	}
	return nil
}

type loginServer struct {
	msg.UserServiceServer
	calls atomic.Int32
}

func (l *loginServer) Login(ctx context.Context, in *msg.CSLogin) (*msg.SCLogin, error) {
	l.calls.Add(1)
	c := ctx.(core.Context)
	if err := c.Push(int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerLogout), c.UID(), &msg.SCServerLogout{}); err != nil {
		return nil, err
	}
	return l.UserServiceServer.Login(ctx, in)
}

func playerClient(t *testing.T, g *gateStore, opts ...grpc.ServerOption) (intra.TunnelServiceClient, *loginServer) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	do := domain.NewUserDomain(userStore{g})
	m, stop := core.NewManagerWithSID(log, g, do, startup.ServerID(5))
	t.Cleanup(stop)
	login := &loginServer{UserServiceServer: usersvc.NewUserService(log, biz.NewUserUseCase(m, do, storage.NewStorageDomain(log), log))}
	return servePlayer(t, m, login, opts...), login
}

func servePlayer(t *testing.T, m *core.Manager, user msg.UserServiceServer, opts ...grpc.ServerOption) intra.TunnelServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(opts...)
	intra.RegisterTunnelServiceServer(server, NewTunnelService(slog.Default(), m, services.NewPlayerServices(nil, nil, nil, nil, user)))
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	t.Cleanup(server.Stop)
	cc, err := grpc.NewClient("passthrough:///player", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return intra.NewTunnelServiceClient(cc)
}

func open(t *testing.T, client intra.TunnelServiceClient) intra.TunnelService_TunnelClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	stream, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx, xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "5"))
	require.NoError(t, err)
	return stream
}

func bind(t *testing.T, stream intra.TunnelService_TunnelClient, session string) *binding.Envelope {
	t.Helper()
	require.NoError(t, stream.Send(&intra.TunnelRequest{Obj: 17, Envelope: ownership.Binding(17, session, ownership.Token{})}))
	ack, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, int64(17), ack.Obj)
	require.True(t, ack.Envelope.Bind)
	require.Equal(t, session, ack.Envelope.Session)
	require.Equal(t, int64(17), ack.Envelope.Uid)
	return ack.Envelope
}

func command(t *testing.T, b *binding.Envelope, id string) *intra.TunnelRequest {
	t.Helper()
	e := ownership.Reply(b)
	e.CommandId = id
	e.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
	req := &intra.TunnelRequest{Obj: 17, Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login), Envelope: e, Index: 2}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	e.Digest = sum[:]
	return req
}

func TestPlayerStreamLogin(t *testing.T) {
	t.Parallel()
	g := new(gateStore)
	client, login := playerClient(t, g)
	stream := open(t, client)
	b := bind(t, stream, "first")
	require.Equal(t, ownership.Token{Epoch: 1, BootID: "boot", ActivationID: "one"}, ownership.TokenOf(b))
	require.Equal(t, int64(1), g.saved.Load())
	req := command(t, b, "login")
	require.NoError(t, stream.Send(req))
	require.NoError(t, stream.Send(req))
	push, err := stream.Recv()
	require.NoError(t, err)
	require.True(t, proto.Equal(ownership.Reply(b), push.Envelope))
	require.Equal(t, int32(1), push.Index)
	out, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, int64(17), out.Obj)
	require.True(t, proto.Equal(ownership.Reply(req.Envelope), out.Envelope))
	require.Equal(t, req.Index, out.Index)
	sc := new(msg.SCLogin)
	require.NoError(t, proto.Unmarshal(out.Data, sc))
	require.True(t, sc.Newborn)
	require.Equal(t, msg.SCLogin_Succeeded, sc.Code)
	require.NoError(t, stream.CloseSend())
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	second := open(t, client)
	b2 := bind(t, second, "new")
	require.Equal(t, ownership.TokenOf(b), ownership.TokenOf(b2))
	require.Equal(t, int32(1), g.acquired.Load())
	require.NoError(t, second.Send(req))
	_, err = second.Recv()
	require.Error(t, err)
	require.Equal(t, int32(1), login.calls.Load())
}

func TestPlayerStreamInvalidBindAndRedirect(t *testing.T) {
	t.Parallel()
	g := &gateStore{redirect: true}
	client, login := playerClient(t, g)
	for _, bad := range []*intra.TunnelRequest{
		{Obj: 17},
		{Obj: 17, Envelope: ownership.Binding(18, "a", ownership.Token{})},
		{Obj: 18, Envelope: ownership.Binding(17, "b", ownership.Token{})},
		{Obj: 17, Envelope: ownership.Binding(17, "c", ownership.Token{}), Data: []byte{1}},
	} {
		stream := open(t, client)
		require.NoError(t, stream.Send(bad))
		_, err := stream.Recv()
		require.Error(t, err)
	}
	require.Zero(t, g.acquired.Load())
	stream := open(t, client)
	ack := bind(t, stream, "redirect")
	require.Equal(t, "other", ack.RedirectBoot)
	require.Zero(t, ownership.TokenOf(ack))
	_, err := stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, login.calls.Load())
}

func TestPushSequenceStopsBeforeWrap(t *testing.T) {
	t.Parallel()
	last := pushSequence(math.MaxInt32 - 1)
	ordinary := &intra.TunnelResponse{Index: 5, Envelope: &binding.Envelope{CommandId: "request"}}
	require.NoError(t, last.number(ordinary))
	require.Equal(t, int32(5), ordinary.Index)
	push := &intra.TunnelResponse{Envelope: &binding.Envelope{}}
	require.NoError(t, last.number(push))
	require.Equal(t, int32(math.MaxInt32), push.Index)
	require.ErrorIs(t, last.number(push), ownership.ErrEnvelope)
}

func TestPlayerPreDrain(t *testing.T) {
	t.Parallel()
	store := new(gateStore)
	gate := admission.New(store)
	client, login := playerClient(t, store, grpc.ChainStreamInterceptor(ownership.ProbeContext(store), gate.Stream))
	_, err := open(t, client).Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Zero(t, store.acquired.Load())
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	stream := open(t, client)
	b := bind(t, stream, "live")
	require.Equal(t, "draining", gate.BeginDrain().State)
	require.Equal(t, 1, gate.Status().Connections)
	require.NoError(t, stream.Send(command(t, b, "late")))
	_, err = stream.Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Zero(t, login.calls.Load())
	require.Equal(t, "drained", gate.Status().State)
	_, err = open(t, client).Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.EqualValues(t, 1, store.acquired.Load())
	require.True(t, store.Valid())
}
