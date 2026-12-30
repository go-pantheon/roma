package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/prometheus/client_golang/prometheus"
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

type memGuildStore struct {
	mu         sync.Mutex
	node       ownership.Node
	docs       map[int64]bson.M
	held       map[int64]ownership.Token
	epoch      map[int64]int64
	acquireErr error
	saveErr    error
	releaseErr error
	onAcquire  func(ctx context.Context, id int64) error
	acquires   atomic.Int32
	saves      atomic.Int32
	releases   atomic.Int32
}

func newMemGuildStore(node ownership.Node) *memGuildStore {
	return &memGuildStore{
		node:  node,
		docs:  make(map[int64]bson.M),
		held:  make(map[int64]ownership.Token),
		epoch: make(map[int64]int64),
	}
}

func (s *memGuildStore) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	s.acquires.Add(1)
	if s.onAcquire != nil {
		if err := s.onAcquire(ctx, id); err != nil {
			return ownership.Token{}, nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acquireErr != nil {
		return ownership.Token{}, nil, s.acquireErr
	}
	if !s.node.Valid() {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	doc, ok := s.docs[id]
	if !ok {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		doc = maps.Clone(create)
		if _, exists := doc["_id"]; !exists {
			doc["_id"] = id
		}
		if _, exists := doc["version"]; !exists {
			doc["version"] = int64(0)
		}
		s.docs[id] = doc
	}
	s.epoch[id]++
	tok := ownership.Token{
		Epoch:        s.epoch[id],
		BootID:       s.node.BootID(),
		ActivationID: fmt.Sprintf("guild-%d-%d", id, s.epoch[id]),
	}
	s.held[id] = tok
	raw, err := bson.Marshal(doc)
	if err != nil {
		return ownership.Token{}, nil, err
	}
	return tok, raw, nil
}

func (s *memGuildStore) Save(_ context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	s.saves.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	if !s.node.Valid() || s.held[id] != t {
		return ownership.ErrFenced
	}
	doc, ok := s.docs[id]
	if !ok {
		return ownership.ErrMissing
	}
	if cur, _ := doc["version"].(int64); cur != version {
		return ownership.ErrFenced
	}
	for k, v := range set {
		doc[k] = v
	}
	doc["version"] = version + 1
	return nil
}

func (s *memGuildStore) Release(_ context.Context, id int64, t ownership.Token, _ int64) error {
	s.releases.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseErr != nil {
		return s.releaseErr
	}
	if s.held[id] == t {
		delete(s.held, id)
	}
	return nil
}

func (s *memGuildStore) Valid(t ownership.Token) bool {
	return s.node.Valid() && t.Epoch > 0 && t.BootID == s.node.BootID() && t.ActivationID != ""
}

type guildMockStream struct {
	intra.TunnelService_TunnelServer
	parts   []*intra.TunnelRequest
	ack     *bindingv1.Envelope
	replies []*intra.TunnelResponse
	md      metadata.MD
	sendErr error
	onRecv  func(*intra.TunnelRequest)
}

func guildMetadata(uid, oid, sid string) metadata.MD {
	return metadata.Pairs(
		xcontext.CtxUID, uid,
		xcontext.CtxOID, oid,
		xcontext.CtxSID, sid,
		xcontext.CtxStatus, "1",
		xcontext.CtxColor, "green",
	)
}

func (s *guildMockStream) Context() context.Context {
	md := s.md
	if md == nil {
		md = guildMetadata("17", "72", "1")
	}
	return metadata.NewIncomingContext(context.Background(), md)
}

func (s *guildMockStream) Recv() (*intra.TunnelRequest, error) {
	if len(s.parts) == 0 {
		return nil, io.EOF
	}
	p := s.parts[0]
	s.parts = s.parts[1:]
	if s.onRecv != nil {
		s.onRecv(p)
	}
	return p, nil
}

func (s *guildMockStream) Send(p *intra.TunnelResponse) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	if p.GetEnvelope().GetBind() {
		s.ack = p.Envelope
	} else {
		s.replies = append(s.replies, p)
	}
	return nil
}

func guildHello(uid, oid int64, op int32) *intra.TunnelRequest {
	return &intra.TunnelRequest{
		Mod:      guildMod,
		Seq:      op,
		Obj:      oid,
		Envelope: ownership.Binding(uid, rand.Text(), ownership.Token{}),
	}
}

func guildApproveData(targetUID int64) []byte {
	buf := make([]byte, 9)
	buf[0] = 1
	binary.BigEndian.PutUint64(buf[1:], uint64(targetUID))
	return buf
}

func newTestGuildTunnel(t *testing.T, node ownership.Node, store *memGuildStore) *TunnelService {
	t.Helper()
	uc, drainRooms := biz.NewRoomUseCase(frameRepo{}, node)
	t.Cleanup(drainRooms)
	gr := guild.New(store, node)
	t.Cleanup(func() { _ = gr.DrainResult() })
	return NewGuildTunnelService(
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		services.NewRoomServices(detailServer{}),
		uc,
		gr,
	).(*TunnelService)
}

func TestGuildTunnelDisabledRejects(t *testing.T) {
	t.Parallel()
	svc := testTunnel(t, nil)
	stream := &guildMockStream{parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
	err := svc.Tunnel(stream)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NotEqual(t, codes.NotFound, status.Code(err))
	require.Nil(t, stream.ack)
	require.Empty(t, stream.replies)
}

func TestGuildTunnelPreBindRejections(t *testing.T) {
	t.Parallel()

	t.Run("context_and_sid_checks", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			mutate func(metadata.MD)
			want   codes.Code
		}{
			"cross_color":  {mutate: func(md metadata.MD) { md.Set(xcontext.CtxColor, "blue") }, want: codes.PermissionDenied},
			"empty_color":  {mutate: func(md metadata.MD) { md.Set(xcontext.CtxColor, "") }, want: codes.PermissionDenied},
			"non_gate":     {mutate: func(md metadata.MD) { md.Set(xcontext.CtxStatus, "0") }, want: codes.PermissionDenied},
			"missing_sid":  {mutate: func(md metadata.MD) { md.Delete(xcontext.CtxSID) }, want: codes.InvalidArgument},
			"zero_sid":     {mutate: func(md metadata.MD) { md.Set(xcontext.CtxSID, "0") }, want: codes.InvalidArgument},
			"negative_sid": {mutate: func(md metadata.MD) { md.Set(xcontext.CtxSID, "-3") }, want: codes.InvalidArgument},
			"bad_sid":      {mutate: func(md metadata.MD) { md.Set(xcontext.CtxSID, "abc") }, want: codes.InvalidArgument},
			"zero_uid":     {mutate: func(md metadata.MD) { md.Set(xcontext.CtxUID, "0") }, want: codes.InvalidArgument},
			"zero_oid":     {mutate: func(md metadata.MD) { md.Set(xcontext.CtxOID, "0") }, want: codes.InvalidArgument},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				store := newMemGuildStore(frameNode{})
				svc := newTestGuildTunnel(t, frameNode{}, store)
				md := guildMetadata("17", "72", "1")
				tc.mutate(md)
				stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
				err := svc.Tunnel(stream)
				require.Equal(t, tc.want, status.Code(err))
				require.Zero(t, store.acquires.Load())
				require.Nil(t, stream.ack)
			})
		}
	})

	t.Run("invalid_hello_frames", func(t *testing.T) {
		t.Parallel()
		for name, alter := range map[string]func(*intra.TunnelRequest){
			"bad_seq_low":  func(p *intra.TunnelRequest) { p.Seq = 100 },
			"bad_seq_high": func(p *intra.TunnelRequest) { p.Seq = 105 },
			"data_version": func(p *intra.TunnelRequest) { p.DataVersion = 1 },
			"nonempty":     func(p *intra.TunnelRequest) { p.Data = []byte{1} },
			"frag_id":      func(p *intra.TunnelRequest) { p.FragId = 1 },
			"frag_count":   func(p *intra.TunnelRequest) { p.FragCount = 2 },
			"frag_index":   func(p *intra.TunnelRequest) { p.FragIndex = 1 },
			"wrong_obj":    func(p *intra.TunnelRequest) { p.Obj = 73 },
			"nil_env":      func(p *intra.TunnelRequest) { p.Envelope = nil },
			"wrong_uid":    func(p *intra.TunnelRequest) { p.Envelope.Uid = 18 },
			"nonzero_ep":   func(p *intra.TunnelRequest) { p.Envelope.Epoch = 1 },
			"not_bind":     func(p *intra.TunnelRequest) { p.Envelope.Bind = false },
			"empty_sess":   func(p *intra.TunnelRequest) { p.Envelope.Session = "" },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				store := newMemGuildStore(frameNode{})
				svc := newTestGuildTunnel(t, frameNode{}, store)
				h := guildHello(17, 72, guildSeqCreate)
				alter(h)
				stream := &guildMockStream{parts: []*intra.TunnelRequest{h}}
				err := svc.Tunnel(stream)
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				require.Zero(t, store.acquires.Load())
				require.Nil(t, stream.ack)
			})
		}
	})
}

func TestGuildTunnelBindErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing_maps_to_exact_not_found", func(t *testing.T) {
		t.Parallel()
		store := newMemGuildStore(frameNode{})
		svc := newTestGuildTunnel(t, frameNode{}, store)
		stream := &guildMockStream{parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqDetail)}}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, "guild missing", status.Convert(err).Message())
		require.Nil(t, stream.ack)
	})

	t.Run("redirect_boot_returns_nil_with_redirect_envelope", func(t *testing.T) {
		t.Parallel()
		store := newMemGuildStore(frameNode{})
		store.acquireErr = &ownership.OwnedError{BootID: "owner-boot-2"}
		svc := newTestGuildTunnel(t, frameNode{}, store)
		stream := &guildMockStream{parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
		require.NoError(t, svc.Tunnel(stream))
		require.NotNil(t, stream.ack)
		require.Equal(t, "owner-boot-2", stream.ack.RedirectBoot)
		require.Zero(t, ownership.TokenOf(stream.ack))
	})

	for name, tc := range map[string]struct {
		err  error
		want codes.Code
	}{
		"fenced":       {err: ownership.ErrFenced, want: codes.Unavailable},
		"unknown":      {err: ownership.ErrUnknown, want: codes.Unavailable},
		"closed":       {err: ownership.ErrClosed, want: codes.FailedPrecondition},
		"busy":         {err: actor.ErrBusy, want: codes.ResourceExhausted},
		"mongo_outage": {err: errors.New("mongo primary unreachable"), want: codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newMemGuildStore(frameNode{})
			store.acquireErr = tc.err
			svc := newTestGuildTunnel(t, frameNode{}, store)
			stream := &guildMockStream{parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
			err := svc.Tunnel(stream)
			require.Equal(t, tc.want, status.Code(err))
			require.NotEqual(t, codes.NotFound, status.Code(err))
			require.Nil(t, stream.ack)
		})
	}
}

func TestGuildTunnelFrameValidationAndCrossModIsolation(t *testing.T) {
	t.Parallel()

	openAndSend := func(t *testing.T, svc *TunnelService, h *intra.TunnelRequest, build func(ack *bindingv1.Envelope) *intra.TunnelRequest) error {
		t.Helper()
		lis := bufconn.Listen(1 << 20)
		srv := grpc.NewServer()
		intra.RegisterTunnelServiceServer(srv, svc)
		go func() {
			if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				t.Error(err)
			}
		}()
		t.Cleanup(srv.Stop)
		cc, err := grpc.NewClient(
			"passthrough:///guild-frame-test",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := intra.NewTunnelServiceClient(cc).Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
		require.NoError(t, err)
		require.NoError(t, stream.Send(h))
		ack, err := stream.Recv()
		require.NoError(t, err)
		require.NoError(t, stream.Send(build(ack.Envelope)))
		_, err = stream.Recv()
		return err
	}

	for name, tc := range map[string]struct {
		mutate func(*intra.TunnelRequest)
		reSign bool
		want   codes.Code
	}{
		"cross_mod_room": {
			mutate: func(p *intra.TunnelRequest) { p.Mod = int32(mod.ModuleID_Room) },
			reSign: true, want: codes.InvalidArgument,
		},
		"wrong_obj": {
			mutate: func(p *intra.TunnelRequest) { p.Obj = 73 },
			reSign: true, want: codes.InvalidArgument,
		},
		"bad_seq": {
			mutate: func(p *intra.TunnelRequest) { p.Seq = 109 },
			reSign: true, want: codes.InvalidArgument,
		},
		"first_seq_mismatch": {
			mutate: func(p *intra.TunnelRequest) { p.Seq = guildSeqDetail },
			reSign: true, want: codes.InvalidArgument,
		},
		"nonzero_data_version": {
			mutate: func(p *intra.TunnelRequest) { p.DataVersion = 1 },
			reSign: true, want: codes.InvalidArgument,
		},
		"fragment_id": {
			mutate: func(p *intra.TunnelRequest) { p.FragId = 1; p.FragCount = 2; p.FragIndex = 0 },
			reSign: true, want: codes.InvalidArgument,
		},
		"fragment_count_only": {
			mutate: func(p *intra.TunnelRequest) { p.FragCount = 2 },
			reSign: true, want: codes.InvalidArgument,
		},
		"fragment_index_only": {
			mutate: func(p *intra.TunnelRequest) { p.FragIndex = 1 },
			reSign: true, want: codes.InvalidArgument,
		},
		"tampered_digest": {
			mutate: func(p *intra.TunnelRequest) { p.Data = []byte{1, 2} },
			reSign: false, want: codes.InvalidArgument,
		},
		"expired_deadline": {
			mutate: func(p *intra.TunnelRequest) { p.Envelope.DeadlineMs = time.Now().Add(-time.Second).UnixMilli() },
			reSign: false, want: codes.InvalidArgument,
		},
		"wrong_token": {
			mutate: func(p *intra.TunnelRequest) { p.Envelope.Epoch++ },
			reSign: false, want: codes.InvalidArgument,
		},
		"ordered_read_prefix_forbidden": {
			mutate: func(p *intra.TunnelRequest) { p.Envelope.CommandId = "rd1:" + p.Envelope.Session + ":1" },
			reSign: false, want: codes.InvalidArgument,
		},
		"oversized_payload": {
			mutate: func(p *intra.TunnelRequest) { p.Data = make([]byte, maxRoomRequestBytes+1) },
			reSign: true, want: codes.ResourceExhausted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newMemGuildStore(frameNode{})
			svc := newTestGuildTunnel(t, frameNode{}, store)
			err := openAndSend(t, svc, guildHello(17, 72, guildSeqCreate), func(ack *bindingv1.Envelope) *intra.TunnelRequest {
				req := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqCreate, Obj: 72, Index: 1, ConnId: 9, Data: []byte{1}}
				if tc.reSign {
					tc.mutate(req)
					signFrame(t, req, ack)
				} else {
					signFrame(t, req, ack)
					tc.mutate(req)
				}
				return req
			})
			require.Equal(t, tc.want, status.Code(err))
			require.Zero(t, store.saves.Load())
		})
	}

	t.Run("room_stream_rejects_guild_frame", func(t *testing.T) {
		t.Parallel()
		store := newMemGuildStore(frameNode{})
		svc := newTestGuildTunnel(t, frameNode{}, store)
		h := hello(72)
		b := ownership.Binding(2, h.Envelope.Session, frameToken(72))
		bad := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqDetail, Obj: 72, Index: 1, Data: []byte{1}}
		signFrame(t, bad, b)
		s := &fragmentStream{parts: []*intra.TunnelRequest{h, bad}}
		require.Equal(t, codes.InvalidArgument, status.Code(svc.Tunnel(s)))
		require.Zero(t, s.sent)
		require.Zero(t, store.acquires.Load())
	})
}

func TestGuildTunnelCreateApproveDetailAndRoomSameIDIsolation(t *testing.T) {
	t.Parallel()
	store := newMemGuildStore(frameNode{})
	svc := newTestGuildTunnel(t, frameNode{}, store)

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	intra.RegisterTunnelServiceServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	defer srv.Stop()

	cc, err := grpc.NewClient(
		"passthrough:///guild-e2e",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := intra.NewTunnelServiceClient(cc)

	// 1. Room 72 works via Room module (mod=6).
	roomStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, gateMetadata("72")))
	require.NoError(t, err)
	require.NoError(t, roomStream.Send(hello(72)))
	roomAck, err := roomStream.Recv()
	require.NoError(t, err)
	detailReqData, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	roomReq := &intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: 72, Index: 3, ConnId: 1, Data: detailReqData}
	signFrame(t, roomReq, roomAck.Envelope)
	require.NoError(t, roomStream.Send(roomReq))
	roomResp, err := roomStream.Recv()
	require.NoError(t, err)
	require.Equal(t, int32(mod.ModuleID_Room), roomResp.Mod)
	require.NoError(t, roomStream.CloseSend())
	_, err = roomStream.Recv()
	require.ErrorIs(t, err, io.EOF)

	// 2. Guild 72 does not exist yet despite Room 72 existing -> NotFound "guild missing".
	missStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	require.NoError(t, missStream.Send(guildHello(17, 72, guildSeqDetail)))
	_, err = missStream.Recv()
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, "guild missing", status.Convert(err).Message())

	// 3. Create hello followed immediately by EOF must not create the guild.
	abortStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	require.NoError(t, abortStream.Send(guildHello(17, 72, guildSeqCreate)))
	_, err = abortStream.Recv()
	require.NoError(t, err)
	require.NoError(t, abortStream.CloseSend())
	_, err = abortStream.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, store.saves.Load())

	// Non-create on v0 uncommitted reservation must still return NotFound "guild missing".
	stillMiss, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("18", "72", "2")))
	require.NoError(t, err)
	require.NoError(t, stillMiss.Send(guildHello(18, 72, guildSeqDetail)))
	_, err = stillMiss.Recv()
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, "guild missing", status.Convert(err).Message())

	// 4. Leader (UID 17, SID 1) creates guild 72.
	leaderStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	require.NoError(t, leaderStream.Send(guildHello(17, 72, guildSeqCreate)))
	leaderAck, err := leaderStream.Recv()
	require.NoError(t, err)
	createReq := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqCreate, Obj: 72, Index: 10, ConnId: 4, Data: []byte{1}}
	signFrame(t, createReq, leaderAck.Envelope)
	require.NoError(t, leaderStream.Send(createReq))
	createResp, err := leaderStream.Recv()
	require.NoError(t, err)
	require.Equal(t, guildMod, createResp.Mod)
	require.Equal(t, guildSeqCreate, createResp.Seq)
	require.Equal(t, int64(72), createResp.Obj)
	require.Equal(t, int32(10), createResp.Index)
	require.Equal(t, int32(4), createResp.ConnId)
	require.Zero(t, createResp.DataVersion)
	require.Equal(t, createReq.Envelope.CommandId, createResp.Envelope.CommandId)
	require.GreaterOrEqual(t, len(createResp.Data), 2)
	require.Equal(t, byte(1), createResp.Data[0])
	require.Equal(t, byte(0), createResp.Data[1])

	// Duplicate replay of exact createReq on another stream sharing the activation -> AlreadyExists.
	dupStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	dupHello := guildHello(17, 72, guildSeqCreate)
	dupHello.Envelope.Session = leaderAck.Envelope.Session
	require.NoError(t, dupStream.Send(dupHello))
	_, err = dupStream.Recv()
	require.NoError(t, err)
	require.NoError(t, dupStream.Send(proto.CloneOf(createReq)))
	_, err = dupStream.Recv()
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// 5. Cross-server applicant (UID 18, SID 2) applies to guild 72.
	appStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("18", "72", "2")))
	require.NoError(t, err)
	require.NoError(t, appStream.Send(guildHello(18, 72, guildSeqApply)))
	appAck, err := appStream.Recv()
	require.NoError(t, err)
	applyReq := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqApply, Obj: 72, Index: 1, ConnId: 6, Data: []byte{1}}
	signFrame(t, applyReq, appAck.Envelope)
	require.NoError(t, appStream.Send(applyReq))
	applyResp, err := appStream.Recv()
	require.NoError(t, err)
	require.Equal(t, byte(1), applyResp.Data[0])
	require.Equal(t, byte(0), applyResp.Data[1])
	require.NoError(t, appStream.CloseSend())
	_, err = appStream.Recv()
	require.ErrorIs(t, err, io.EOF)

	// 6. Leader approves offline applicant 18 on the same leader stream (firstSeq cleared).
	approveReq := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqApprove, Obj: 72, Index: 11, ConnId: 4, Data: guildApproveData(18)}
	signFrame(t, approveReq, leaderAck.Envelope)
	require.NoError(t, leaderStream.Send(approveReq))
	approveResp, err := leaderStream.Recv()
	require.NoError(t, err)
	require.Equal(t, guildSeqApprove, approveResp.Seq)
	require.Equal(t, byte(1), approveResp.Data[0])
	require.Equal(t, byte(0), approveResp.Data[1])

	// 7. Leader queries detail on the same stream.
	detailReq := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqDetail, Obj: 72, Index: 12, ConnId: 4, Data: []byte{1}}
	signFrame(t, detailReq, leaderAck.Envelope)
	require.NoError(t, leaderStream.Send(detailReq))
	detailResp, err := leaderStream.Recv()
	require.NoError(t, err)
	require.Equal(t, guildSeqDetail, detailResp.Seq)
	require.Equal(t, byte(1), detailResp.Data[0])
	require.Equal(t, byte(0), detailResp.Data[1])
	require.NoError(t, leaderStream.CloseSend())
	_, err = leaderStream.Recv()
	require.ErrorIs(t, err, io.EOF)
}

func TestGuildTunnelBindingLostAndSanitizedLogging(t *testing.T) {
	t.Parallel()

	t.Run("binding_lost_before_recv_returns_unavailable", func(t *testing.T) {
		t.Parallel()
		node := &fencableNode{}
		node.valid.Store(true)
		store := newMemGuildStore(node)
		svc := newTestGuildTunnel(t, node, store)

		h := guildHello(17, 72, guildSeqCreate)
		req := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqCreate, Obj: 72, Index: 1, Data: []byte{1}}
		// Token predicted from memGuildStore first acquire.
		ackEnv := ownership.Binding(17, h.Envelope.Session, ownership.Token{Epoch: 1, BootID: "node", ActivationID: "guild-72-1"})
		signFrame(t, req, ackEnv)
		var calls int
		stream := &guildMockStream{
			parts: []*intra.TunnelRequest{h, req},
			onRecv: func(*intra.TunnelRequest) {
				calls++
				if calls == 2 {
					node.valid.Store(false)
				}
			},
		}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Empty(t, stream.replies)
		require.Zero(t, store.saves.Load())
	})

	t.Run("save_error_logs_sanitized_summary_and_keeps_sli_conservation", func(t *testing.T) {
		t.Parallel()
		store := newMemGuildStore(frameNode{})
		store.saveErr = errors.New("secret-guild-mongo-err uid=987654 oid=888777 sid=77")

		uc, drainRooms := biz.NewRoomUseCase(frameRepo{}, frameNode{})
		t.Cleanup(drainRooms)
		gr := guild.New(store, frameNode{})
		t.Cleanup(func() { _ = gr.DrainResult() })

		buf := &tunnelSyncBuf{}
		logger := slog.New(&ctxInspectHandler{next: slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})})
		reg := prometheus.NewRegistry()
		svc := NewGuildTunnelService(logger, services.NewRoomServices(detailServer{}), uc, gr).(*TunnelService)
		svc.sli = sli.NewRecorder(sli.ServiceRoom, reg)

		h := guildHello(987654, 888777, guildSeqCreate)
		req := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqCreate, Obj: 888777, Index: 1, Data: []byte{1}}
		ackEnv := ownership.Binding(987654, h.Envelope.Session, ownership.Token{Epoch: 1, BootID: "node", ActivationID: "guild-888777-1"})
		signFrame(t, req, ackEnv)

		stream := &guildMockStream{
			md:    guildMetadata("987654", "888777", "77"),
			parts: []*intra.TunnelRequest{h, req},
		}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.NotEqual(t, codes.NotFound, status.Code(err))
		require.Empty(t, stream.replies)

		raw := buf.String()
		recs := parseTunnelJSONLogs(t, raw)
		require.Len(t, recs, 1, "expected 1 sanitized guild failure log, got: %s", raw)
		rec := recs[0]
		require.Equal(t, "ERROR", rec["level"])
		require.Equal(t, "guild request failed", rec["msg"])
		require.Equal(t, "room/intra/tunnel", rec["module"])
		require.Equal(t, "guild_create", rec["operation"])
		require.Equal(t, sli.ErrorUnavailable, rec["kind"])
		for _, secret := range []string{"987654", "888777", "secret-guild-mongo-err", h.Envelope.Session, "guild-888777-1"} {
			require.False(t, strings.Contains(raw, secret), "log leaked %q", secret)
		}

		require.Equal(t, uint64(roomCounterVal(t, reg, "pantheon_service_requests_total", nil)), roomDurationCount(t, reg))
	})
}

func TestGuildTunnelDependencyDegradationRecoveryAndIsolation(t *testing.T) {
	t.Parallel()
	node := &fencableNode{}
	node.valid.Store(true)
	store := newMemGuildStore(node)

	var probeOK atomic.Bool
	probeOK.Store(true)
	uc, drainRooms := biz.NewRoomUseCase(frameRepo{}, node)
	t.Cleanup(drainRooms)
	gr := guild.NewWithProbe(store, node, func(context.Context) error {
		if !probeOK.Load() {
			return errors.New("simulated outage")
		}
		return nil
	}, guild.HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	t.Cleanup(func() { _ = gr.DrainResult() })

	svc := NewGuildTunnelService(
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		services.NewRoomServices(detailServer{}),
		uc,
		gr,
	).(*TunnelService)

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	intra.RegisterTunnelServiceServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	t.Cleanup(srv.Stop)

	cc, err := grpc.NewClient(
		"passthrough:///guild-health-e2e",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := intra.NewTunnelServiceClient(cc)

	// Open Room 72 stream and Guild 72 stream on the SAME gRPC connection.
	roomStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, gateMetadata("72")))
	require.NoError(t, err)
	require.NoError(t, roomStream.Send(hello(72)))
	roomAck, err := roomStream.Recv()
	require.NoError(t, err)

	guildStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	require.NoError(t, guildStream.Send(guildHello(17, 72, guildSeqCreate)))
	guildAck, err := guildStream.Recv()
	require.NoError(t, err)

	createReq := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqCreate, Obj: 72, Index: 1, ConnId: 1, Data: []byte{1}}
	signFrame(t, createReq, guildAck.Envelope)
	require.NoError(t, guildStream.Send(createReq))
	createResp, err := guildStream.Recv()
	require.NoError(t, err)
	require.Equal(t, byte(0), createResp.Data[1])

	// Degrade guild dependency.
	probeOK.Store(false)
	require.Eventually(t, func() bool { return !gr.Ready() }, 2*time.Second, 5*time.Millisecond)

	// 1. New Bind (create guild 73 and new bind guild 72) returns exact FailedPrecondition "guild dependency unavailable".
	acquiresBefore := store.acquires.Load()
	for _, tc := range []struct {
		oid int64
		seq int32
	}{{73, guildSeqCreate}, {72, guildSeqDetail}} {
		s, openErr := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("18", fmt.Sprintf("%d", tc.oid), "2")))
		require.NoError(t, openErr)
		require.NoError(t, s.Send(guildHello(18, tc.oid, tc.seq)))
		_, recvErr := s.Recv()
		require.Equal(t, codes.FailedPrecondition, status.Code(recvErr))
		require.Equal(t, "guild dependency unavailable", status.Convert(recvErr).Message())
	}
	require.Equal(t, acquiresBefore, store.acquires.Load())

	// 2. Existing Guild 72 stream gets 2-byte code=5 and stays alive.
	degradedDetail := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqDetail, Obj: 72, Index: 2, ConnId: 1, Data: []byte{1}}
	signFrame(t, degradedDetail, guildAck.Envelope)
	require.NoError(t, guildStream.Send(degradedDetail))
	degradedResp, err := guildStream.Recv()
	require.NoError(t, err)
	require.Equal(t, []byte{guild.WireVersion, guild.CodeUnavailable}, degradedResp.Data)

	// 3. Same gRPC connection Room 72 stream continues succeeding while guild is degraded.
	detailReqData, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	roomReq := &intra.TunnelRequest{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: 72, Index: 3, ConnId: 1, Data: detailReqData}
	signFrame(t, roomReq, roomAck.Envelope)
	require.NoError(t, roomStream.Send(roomReq))
	roomResp, err := roomStream.Recv()
	require.NoError(t, err)
	require.Equal(t, int32(mod.ModuleID_Room), roomResp.Mod)

	// 4. Recover guild dependency: existing Guild 72 stream succeeds with code=0.
	probeOK.Store(true)
	require.Eventually(t, gr.Ready, 2*time.Second, 5*time.Millisecond)

	recoveredDetail := &intra.TunnelRequest{Mod: guildMod, Seq: guildSeqDetail, Obj: 72, Index: 4, ConnId: 1, Data: []byte{1}}
	signFrame(t, recoveredDetail, guildAck.Envelope)
	require.NoError(t, guildStream.Send(recoveredDetail))
	recoveredResp, err := guildStream.Recv()
	require.NoError(t, err)
	require.Equal(t, byte(0), recoveredResp.Data[1])

	// 5. Window deduplication still enforced (replaying recoveredDetail returns AlreadyExists).
	require.NoError(t, guildStream.Send(proto.CloneOf(recoveredDetail)))
	_, err = guildStream.Recv()
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// 6. Global node loss is never masked as FailedPrecondition even when probe is healthy.
	node.valid.Store(false)
	fencedStream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("19", "74", "3")))
	require.NoError(t, err)
	require.NoError(t, fencedStream.Send(guildHello(19, 74, guildSeqCreate)))
	_, err = fencedStream.Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestGuildTunnelColdAcquireOverlapWithDegradedBind(t *testing.T) {
	t.Parallel()
	node := &fencableNode{}
	node.valid.Store(true)
	store := newMemGuildStore(node)

	inAcquire := make(chan struct{})
	releaseAcquire := make(chan struct{})
	var releaseOnce sync.Once
	unblockAcquire := func() { releaseOnce.Do(func() { close(releaseAcquire) }) }
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	store.onAcquire = func(ctx context.Context, _ int64) error {
		if blockFirst.Swap(false) {
			close(inAcquire)
			select {
			case <-releaseAcquire:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	var probeOK atomic.Bool
	probeOK.Store(true)
	uc, drainRooms := biz.NewRoomUseCase(frameRepo{}, node)
	t.Cleanup(drainRooms)
	gr := guild.NewWithProbe(store, node, func(context.Context) error {
		if !probeOK.Load() {
			return errors.New("simulated outage")
		}
		return nil
	}, guild.HealthOptions{
		Interval:  10 * time.Millisecond,
		Timeout:   100 * time.Millisecond,
		Freshness: 500 * time.Millisecond,
		InitialOK: true,
	})
	t.Cleanup(func() {
		unblockAcquire()
		_ = gr.DrainResult()
	})

	svc := NewGuildTunnelService(
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		services.NewRoomServices(detailServer{}),
		uc,
		gr,
	).(*TunnelService)

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	intra.RegisterTunnelServiceServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	t.Cleanup(srv.Stop)

	cc, err := grpc.NewClient(
		"passthrough:///guild-cold-overlap",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := intra.NewTunnelServiceClient(cc)

	// Start first cold bind on guild 72; blocks inside Acquire.
	s1, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("17", "72", "1")))
	require.NoError(t, err)
	require.NoError(t, s1.Send(guildHello(17, 72, guildSeqCreate)))
	s1AckCh := make(chan error, 1)
	go func() {
		_, recvErr := s1.Recv()
		s1AckCh <- recvErr
	}()
	select {
	case <-inAcquire:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first cold Acquire")
	}

	// Degrade dependency while guild 72 is unpublished.
	probeOK.Store(false)
	require.Eventually(t, func() bool { return !gr.Ready() }, 2*time.Second, 5*time.Millisecond)

	// Second concurrent same-ID Bind MUST immediately return exact FailedPrecondition
	// "guild dependency unavailable" (so Janus maps to code=5 without retry).
	s2, err := client.Tunnel(metadata.NewOutgoingContext(ctx, guildMetadata("18", "72", "2")))
	require.NoError(t, err)
	require.NoError(t, s2.Send(guildHello(18, 72, guildSeqCreate)))
	_, err = s2.Recv()
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, "guild dependency unavailable", status.Convert(err).Message())
	require.Equal(t, int32(1), store.acquires.Load())

	unblockAcquire()
	select {
	case err = <-s1AckCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first cold Bind ack")
	}
	require.NoError(t, s1.CloseSend())
}
