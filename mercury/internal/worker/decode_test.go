package worker

import (
	"testing"

	"github.com/go-pantheon/fabrica-util/compress"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/go-pantheon/roma/mercury/gen/task/room"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestDecodeRoomDetail(t *testing.T) {
	t.Parallel()
	w := sender(42)
	for _, size := range []int64{1, 1500} {
		want := &msg.SCRoomDetail{Code: 1, Room: &msg.RoomProto{Members: make(map[int64]*msg.RoomMemberProto)}}
		for id := int64(1); id <= size; id++ {
			want.Room.Members[id] = &msg.RoomMemberProto{JoinedAt: 1700000000}
		}
		req := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 72}, func(_ core.Worker, _, sc proto.Message) error {
			require.True(t, proto.Equal(want, sc))
			return nil
		})
		raw, err := proto.Marshal(want)
		require.NoError(t, err)
		p := req.CSPacket()
		p.Data, p.Compress, err = compress.Compress(raw)
		require.NoError(t, err)
		require.Equal(t, size == 1500, p.Compress)
		wire, err := proto.Marshal(p)
		require.NoError(t, err)
		got, err := w.decode(wire)
		require.NoError(t, err)
		require.NoError(t, req.Receive(w, got))
		require.False(t, got.Compress)
	}
}

func TestRejectInvalidCompression(t *testing.T) {
	t.Parallel()
	for _, data := range [][]byte{nil, []byte("broken")} {
		wire, err := proto.Marshal(&clipkt.Packet{Compress: true, Data: data})
		require.NoError(t, err)
		_, err = sender(42).decode(wire)
		require.Error(t, err)
	}
}

func TestRejectInflatedPacket(t *testing.T) {
	t.Parallel()
	data, ok, err := compress.Compress(make([]byte, (4<<20)+1))
	require.NoError(t, err)
	require.True(t, ok)
	wire, err := proto.Marshal(&clipkt.Packet{Data: data, Compress: true})
	require.NoError(t, err)
	_, err = sender(42).decode(wire)
	require.Error(t, err)
}
