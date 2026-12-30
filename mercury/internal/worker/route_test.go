package worker

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/go-pantheon/roma/mercury/gen/task/room"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/job/system"
	"github.com/go-pantheon/roma/mercury/internal/task"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type captureDialog struct {
	xnet.ClientDialog
	sent xnet.Pack
}

func (d *captureDialog) Send(p xnet.Pack) error {
	d.sent = p
	return nil
}

func sender(uid int64) *Worker {
	return &Worker{userId: uid, log: slog.Default(), session: xnet.DefaultSession(), dialog: &captureDialog{}}
}

func sendPacket(t *testing.T, w *Worker, req task.Taskable) *clipkt.Packet {
	t.Helper()
	_, err := w.send(req)
	require.NoError(t, err)
	p := new(clipkt.Packet)
	require.NoError(t, proto.Unmarshal(w.dialog.(*captureDialog).sent, p))
	return p
}

func TestSendRoute(t *testing.T) {
	t.Parallel()
	w := sender(42)
	heartbeat := system.NewHeartbeatTask()
	heartbeat.ObjectID = 81
	require.EqualValues(t, 42, sendPacket(t, w, heartbeat).RouteId)
	list := room.NewRoomListTask(&msg.CSRoomList{}, nil)
	list.ObjectID = 77
	require.Zero(t, sendPacket(t, w, list).RouteId)
	join := room.NewRequestToJoinRoomTask(&msg.CSRequestToJoinRoom{RoomId: 77}, nil)
	require.EqualValues(t, 77, sendPacket(t, w, join).RouteId)
	invite := room.NewInviteToJoinRoomTask(&msg.CSInviteToJoinRoom{UserId: 99}, nil)
	invite.ObjectID = 77
	require.EqualValues(t, 77, sendPacket(t, w, invite).RouteId)
}

func TestRejectInvalidRoomBeforeSend(t *testing.T) {
	t.Parallel()
	w := sender(42)
	join := room.NewRequestToJoinRoomTask(&msg.CSRequestToJoinRoom{RoomId: 77}, nil)
	join.ObjectID = 78
	_, err := w.send(join)
	require.Error(t, err)
	_, err = w.send(room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: -1}, nil))
	require.Error(t, err)
	_, err = w.send(room.NewInviteToJoinRoomTask(&msg.CSInviteToJoinRoom{UserId: 99}, nil))
	require.Error(t, err)
	require.Zero(t, w.session.CSIndex())
	require.Nil(t, w.dialog.(*captureDialog).sent)
}

func TestCreateRetryPerWorker(t *testing.T) {
	t.Parallel()
	req := room.NewCreateRoomTask(&msg.CSCreateRoom{RoomType: 1}, nil)
	w := sender(42)
	first := sendPacket(t, w, req)
	require.Positive(t, first.RouteId)
	require.Equal(t, first.RouteId, sendPacket(t, w, req).RouteId)
	require.NotEqual(t, first.RouteId, sendPacket(t, sender(43), req).RouteId)
	require.NotEqual(t, first.RouteId, sendPacket(t, w, room.NewCreateRoomTask(req.CS.(*msg.CSCreateRoom), nil)).RouteId)
}

type fragment struct {
	task.Taskable
	index int32
}

func (f fragment) CSPacket() *clipkt.Packet {
	p := f.Taskable.CSPacket()
	p.Obj, p.ConnId = 999, 5
	p.FragId, p.FragCount, p.FragIndex = 12, 2, f.index
	p.Data = p.Data[f.index : f.index+1]
	return p
}

func TestFragmentRouteIgnoresObject(t *testing.T) {
	t.Parallel()
	w := sender(42)
	req := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 77}, nil)
	var data []byte
	for i := range int32(2) {
		p := sendPacket(t, w, fragment{req, i})
		require.EqualValues(t, 77, p.RouteId)
		require.EqualValues(t, 999, p.Obj)
		require.EqualValues(t, 5, p.ConnId)
		require.EqualValues(t, 12, p.FragId)
		require.EqualValues(t, 2, p.FragCount)
		require.Equal(t, i, p.FragIndex)
		data = append(data, p.Data...)
	}
	require.Equal(t, req.CSPacket().Data, data)
}

type loopDialog struct {
	xnet.ClientDialog
	sent     int
	reply    chan xnet.Pack
	response xnet.Pack
}

func (d *loopDialog) Send(_ xnet.Pack) error {
	d.sent++
	if d.sent == 2 {
		d.reply <- d.response
	}
	return nil
}
func (d *loopDialog) Receive() <-chan xnet.Pack { return d.reply }

func TestWorkSendsAllFragmentsBeforeReceive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	w := sender(42)
	w.Stoppable = xsync.NewStopper(time.Second)
	w.taskChan = make(chan task.Taskable, 2)
	var received int
	req := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 77}, func(_ core.Worker, _, _ proto.Message) error {
		received++
		cancel()
		return nil
	})
	p := req.CSPacket()
	var err error
	p.Data, err = proto.Marshal(&msg.SCRoomDetail{Code: 1})
	require.NoError(t, err)
	wire, err := proto.Marshal(p)
	require.NoError(t, err)
	d := &loopDialog{reply: make(chan xnet.Pack, 1), response: wire}
	w.dialog = d
	w.taskChan <- fragment{req, 0}
	w.taskChan <- fragment{req, 1}
	require.ErrorIs(t, w.work(ctx, nil), context.Canceled)
	require.Equal(t, 2, d.sent)
	require.Equal(t, 1, received)
	require.Equal(t, uint32(1), w.RecvMsgCount.Load())
}

func TestFragmentSequenceCannotSwitchRooms(t *testing.T) {
	t.Parallel()
	w := sender(42)
	a := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 77}, nil)
	b := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 78}, nil)
	_, err := w.send(fragment{a, 1})
	require.Error(t, err)
	_, err = w.send(fragment{a, 0})
	require.NoError(t, err)
	_, err = w.send(fragment{b, 1})
	require.Error(t, err)
	_, err = w.send(system.NewHeartbeatTask())
	require.Error(t, err)
	_, err = w.send(fragment{a, 1})
	require.NoError(t, err)
	require.Equal(t, uint32(2), w.SentMsgCount.Load())
}

func TestFragmentReplyMatchesFirstFragmentIndex(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, replyIndex int32, wantErr bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		w := sender(42)
		w.Stoppable = xsync.NewStopper(time.Second)
		w.taskChan = make(chan task.Taskable, 2)
		var received int
		req := room.NewRoomDetailTask(&msg.CSRoomDetail{RoomId: 77}, func(_ core.Worker, _, _ proto.Message) error {
			received++
			cancel()
			return nil
		})
		p := req.CSPacket()
		p.Index = replyIndex
		p.RouteId = 77
		var err error
		p.Data, err = proto.Marshal(&msg.SCRoomDetail{Code: 1})
		require.NoError(t, err)
		wire, err := proto.Marshal(p)
		require.NoError(t, err)
		w.dialog = &loopDialog{reply: make(chan xnet.Pack, 1), response: wire}
		w.taskChan <- fragment{req, 0}
		w.taskChan <- fragment{req, 1}
		err = w.work(ctx, nil)
		if wantErr {
			require.Error(t, err)
			require.NotErrorIs(t, err, context.Canceled)
			require.Zero(t, received)
		} else {
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, received)
		}
	}

	t.Run("accepts_first_fragment_index_1", func(t *testing.T) {
		t.Parallel()
		runCase(t, 1, false)
	})
	t.Run("rejects_second_fragment_index_2", func(t *testing.T) {
		t.Parallel()
		runCase(t, 2, true)
	})
}
