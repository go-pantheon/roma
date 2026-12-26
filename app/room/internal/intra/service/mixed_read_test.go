package service

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	roomservice "github.com/go-pantheon/roma/app/room/internal/app/room/gate/service"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type mixedStore struct {
	frameRepo
	saved                     space.State
	savedAt                   time.Time
	acquires, saves, releases int
}

func mixedSnapshot(s space.State) space.State {
	s.Members = slices.Clone(s.Members)
	s.Requests = slices.Clone(s.Requests)
	s.Invitees = slices.Clone(s.Invitees)
	return s
}

func (r *mixedStore) Acquire(_ context.Context, id int64, _ bool) (ownership.Token, space.State, error) {
	r.acquires++
	return frameToken(id), mixedSnapshot(r.saved), nil
}

func (r *mixedStore) Save(_ context.Context, token ownership.Token, s space.State) error {
	r.saves++
	if token != frameToken(r.saved.ID) || s.ID != r.saved.ID || s.Version != r.saved.Version || r.releases != 0 {
		return ownership.ErrFenced
	}
	r.saved = mixedSnapshot(s)
	r.savedAt = time.Now()
	r.saved.Version++
	return nil
}

func (r *mixedStore) Release(_ context.Context, id int64, token ownership.Token, version int64) error {
	r.releases++
	if id != r.saved.ID || token != frameToken(id) || version != r.saved.Version {
		return ownership.ErrFenced
	}
	return nil
}

type mixedStream struct {
	*fragmentStream
	t        *testing.T
	commands []*intra.TunnelRequest
}

func (s *mixedStream) Send(out *intra.TunnelResponse) error {
	if out.GetEnvelope().GetBind() {
		return s.fragmentStream.Send(out)
	}
	t := s.t
	require.Less(t, s.sent, len(s.commands))
	in := s.commands[s.sent]
	require.Equal(t, in.Index, out.Index)
	require.Equal(t, in.ConnId, out.ConnId)
	require.Equal(t, in.Obj, out.Obj)
	require.Equal(t, in.Mod, out.Mod, "unexpected response at index %d: %v", in.Index, out)
	require.Equal(t, in.Seq, out.Seq)
	require.True(t, proto.Equal(ownership.Reply(in.Envelope), out.Envelope))
	if in.Seq == int32(seq.RoomSeq_InviteToJoinRoom) {
		reply := new(msg.SCInviteToJoinRoom)
		require.NoError(t, proto.Unmarshal(out.Data, reply))
		require.Equal(t, msg.SCInviteToJoinRoom_Succeeded, reply.Code)
	} else {
		reply := new(msg.SCRoomDetail)
		require.NoError(t, proto.Unmarshal(out.Data, reply))
		require.Equal(t, msg.SCRoomDetail_Succeeded, reply.Code)
		room := reply.GetRoom()
		require.EqualValues(t, 72, room.GetBasic().GetId())
		require.Equal(t, "2", room.GetBasic().GetCreator().GetId())
		if in.Envelope.Uid == 2 {
			require.Len(t, room.Members, 1)
			require.Equal(t, "2", room.Members[2].GetUser().GetId())
			require.Equal(t, []int64{7}, room.Requests)
			if s.sent == len(s.commands)-1 {
				require.Equal(t, []int64{9}, room.Invitees)
			} else {
				require.Empty(t, room.Invitees)
			}
		} else {
			require.Empty(t, room.Members)
			require.Empty(t, room.Requests)
			require.Empty(t, room.Invitees)
		}
	}
	return s.fragmentStream.Send(out)
}

func mixedRun(t *testing.T, svc intra.TunnelServiceServer, uid int64, commands []*intra.TunnelRequest) {
	t.Helper()
	h := hello(72)
	h.Envelope.Uid = uid
	md := gateMetadata("72")
	md.Set(xcontext.CtxUID, strconv.FormatInt(uid, 10))
	binding := ownership.Binding(uid, h.Envelope.Session, frameToken(72))
	ordinal := 0
	for _, p := range commands {
		p.Mod = h.Mod
		if p.Seq == int32(seq.RoomSeq_InviteToJoinRoom) {
			signFrame(t, p, binding)
			continue
		}
		ordinal++
		p.Seq = h.Seq
		p.Envelope = ownership.Reply(binding)
		p.Envelope.CommandId = "rd1:" + binding.Session + ":" + strconv.Itoa(ordinal)
		p.Envelope.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
		require.NoError(t, err)
		digest := sha256.Sum256(raw)
		p.Envelope.Digest = digest[:]
	}
	stream := &mixedStream{
		fragmentStream: &fragmentStream{md: md, parts: append([]*intra.TunnelRequest{h}, commands...)},
		t:              t, commands: commands,
	}
	require.NoError(t, svc.Tunnel(stream), "uid=%d replies=%d", uid, stream.sent)
	require.True(t, proto.Equal(binding, stream.ack))
	require.Empty(t, stream.parts)
	require.Equal(t, len(commands), stream.sent)
}

func TestRoomMixedReadThenInvite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		initial := space.New(72, 2, 1, 123)
		initial.Requests = []int64{7}
		store := &mixedStore{saved: mixedSnapshot(initial)}
		uc, drain := biz.NewRoomUseCase(store, frameNode{})
		defer drain()
		rooms := services.NewRoomServices(roomservice.NewRoomService(uc))
		svc := NewTunnelService(slog.New(slog.NewTextHandler(io.Discard, nil)), rooms, uc)

		const reads = windowSize + 1
		commands := windowCommands(t, reads+2)
		invite := commands[reads]
		invite.Seq = int32(seq.RoomSeq_InviteToJoinRoom)
		data, err := proto.Marshal(&msg.CSInviteToJoinRoom{UserId: 9})
		require.NoError(t, err)
		invite.Data = data
		start := time.Now()
		mixedRun(t, svc, 2, commands)
		mixedRun(t, svc, 9, windowCommands(t, 1))
		require.Equal(t, start, time.Now())

		// Observe the scheduled checkpoint before shutdown can flush dirty state.
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		want := initial
		want.Invitees = []int64{9}
		want.Version++
		require.Equal(t, 1, store.acquires)
		require.Equal(t, 1, store.saves)
		require.Equal(t, start.Add(100*time.Millisecond), store.savedAt)
		require.Equal(t, want, store.saved)
		require.Zero(t, store.releases)
		require.NoError(t, uc.DrainResult())
		require.Equal(t, 1, store.releases)
		require.Equal(t, 1, store.saves)
	})
}
