package client

import (
	"errors"
	"strings"
	"testing"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	pkt "github.com/go-pantheon/roma/gen/api/client/packet"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

const draining = "gateway draining"

func TestDrainRefusal(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []struct {
		name string
		gate Gate
	}{{"tcp", GateA}, {"ws", GateB}} {
		for _, tc := range []struct {
			name   string
			op     seq.RoomSeq
			reason string
			want   error
		}{
			{"list", seq.RoomSeq_RoomList, draining, ErrGatewayDraining},
			{"detail", seq.RoomSeq_RoomDetail, draining, ErrGatewayDraining},
			{"create", seq.RoomSeq_CreateRoom, draining, ErrGatewayDraining},
			{"read full", seq.RoomSeq_RoomDetail, "room_read_window_full", ErrRoomReadWindowFull},
			{"command full", seq.RoomSeq_CreateRoom, "room_command_window_full", ErrRoomCommandWindowFull},
			{"busy", seq.RoomSeq_RoomDetail, "room_read_busy", ErrRoomReadBusy},
			{"unavailable", seq.RoomSeq_RoomDetail, "gateway unavailable", ErrOutcomeUnknown},
			{"near match", seq.RoomSeq_RoomList, draining + " ", ErrOutcomeUnknown},
			{"not a window", seq.RoomSeq_RoomList, "room_command_window_full", ErrOutcomeUnknown},
		} {
			t.Run(endpoint.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				s, p := handshake(t, endpoint.gate, "")
				loginBeforeDrain(t, s, p)
				id := int64(72)
				var in, out proto.Message = &msg.CSRoomDetail{RoomId: id}, new(msg.SCRoomDetail)
				oid := id
				switch tc.op {
				case seq.RoomSeq_CreateRoom:
					in, out = &msg.CSCreateRoom{RoomType: 4}, new(msg.SCCreateRoom)
				case seq.RoomSeq_RoomList:
					id, oid = 0, 1
					in, out = new(msg.CSRoomList), new(msg.SCRoomList)
				}
				done := async(func() error { return s.Room(t.Context(), id, tc.op, in, out) })
				q := p.read(t, proto.Clone(in))
				if q.Index != 38 || q.Mod != int32(mod.ModuleID_Room) || q.Seq != int32(tc.op) || q.RouteId != id {
					t.Fatal("unexpected request")
				}
				sendRefusal(t, p, q, oid, tc.reason)
				checkRefusal(t, s, p, <-done, tc.want, 39)
			})
		}
	}
}

func checkRefusal(t *testing.T, s *Session, p *peer, err, want error, next int32) {
	t.Helper()
	if !errors.Is(err, want) || s.Pushes() != 0 {
		t.Fatal("wrong refusal classification")
	}
	if !errors.Is(want, ErrRejected) {
		if errors.Is(err, ErrRejected) {
			t.Fatal("unconfirmed outcome counted as rejection")
		}
		p.checkClosed(t, s)
		return
	}
	if !errors.Is(err, ErrRejected) || p.client.closes.Load() != 0 {
		t.Fatal("confirmed refusal misclassified or closed session")
	}
	for _, other := range []error{ErrGatewayDraining, ErrRoomCommandWindowFull, ErrRoomReadWindowFull, ErrRoomReadBusy} {
		if errors.Is(err, other) != errors.Is(want, other) {
			t.Fatal("refusal reasons overlap")
		}
	}
	checkHeartbeat(t, s, p, next)
	check(t, s.Close())
}

func loginBeforeDrain(t *testing.T, s *Session, p *peer) {
	t.Helper()
	done := async(func() error { return s.Login(t.Context(), false) })
	q := p.read(t, new(msg.CSLogin))
	q.Obj = largeUID
	p.send(t, q, &msg.SCLogin{Code: msg.SCLogin_Succeeded, User: &msg.UserProto{Basic: &msg.UserBasicProto{Id: encoded(t, largeUID)}}})
	check(t, <-done)
}

func sendRefusal(t *testing.T, p *peer, q *pkt.Packet, oid int64, reason string) {
	t.Helper()
	p.send(t, &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), Index: q.Index, ConnId: q.ConnId, Obj: oid, RouteId: oid},
		&msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: reason})
}

func TestPlayerDrain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		oid  int64
		want error
	}{
		{"login", largeUID, ErrGatewayDraining},
		{"foreign login", largeUID + 1, ErrMismatch},
		{"heartbeat", largeUID, ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateB, "")
			var done <-chan error
			var q *pkt.Packet
			if tc.name == "heartbeat" {
				done = async(func() error { return s.Heartbeat(t.Context()) })
				q = p.read(t, new(msg.CSHeartbeat))
			} else {
				done = async(func() error { return s.Login(t.Context(), false) })
				q = p.read(t, new(msg.CSLogin))
			}
			sendRefusal(t, p, q, tc.oid, draining)
			checkRefusal(t, s, p, <-done, tc.want, 38)
		})
	}
}

func TestDrainCorrelation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*pkt.Packet, *msg.SCServerUnexpectedErr)
	}{
		{"index", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Index++ }},
		{"zero index", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Index = 0 }},
		{"connection", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.ConnId++ }},
		{"list object", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Obj = 0 }},
		{"list route", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.RouteId = 0 }},
		{"outer module", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Mod = int32(mod.ModuleID_Room) }},
		{"outer operation", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Seq++ }},
		{"inner module", func(_ *pkt.Packet, b *msg.SCServerUnexpectedErr) { b.Mod = int32(mod.ModuleID_User) }},
		{"inner operation", func(_ *pkt.Packet, b *msg.SCServerUnexpectedErr) { b.Seq = int32(seq.RoomSeq_RoomDetail) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateA, "")
			done := async(func() error {
				return s.Room(t.Context(), 0, seq.RoomSeq_RoomList, new(msg.CSRoomList), new(msg.SCRoomList))
			})
			q := p.read(t, new(msg.CSRoomList))
			h := &pkt.Packet{Index: q.Index, Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), RouteId: 1, Obj: 1, Compress: true}
			b := &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: draining}
			tc.mutate(h, b)
			p.send(t, h, b)
			err := <-done
			if !errors.Is(err, ErrMismatch) || errors.Is(err, ErrRejected) || strings.Contains(err.Error(), draining) {
				t.Fatal("uncorrelated drain admitted or leaked")
			}
			p.checkClosed(t, s)
		})
	}
}

func TestLateDrainDuringHeartbeat(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []struct {
		name string
		gate Gate
	}{{"tcp", GateA}, {"ws", GateB}} {
		t.Run(endpoint.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, endpoint.gate, "")
			loginBeforeDrain(t, s, p)
			// Make the original and subsequent targets and operation numbers
			// identical. The earlier refusal must not settle a new heartbeat.
			done := async(func() error {
				return s.Room(t.Context(), largeUID, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: largeUID}, new(msg.SCRoomDetail))
			})
			q := p.read(t, new(msg.CSRoomDetail))
			sendRefusal(t, p, q, largeUID, draining)
			if !errors.Is(<-done, ErrGatewayDraining) {
				t.Fatal("missing first refusal")
			}
			done = async(func() error { return s.Heartbeat(t.Context()) })
			beat := p.read(t, new(msg.CSHeartbeat))
			if beat.Index != q.Index+1 || beat.Mod != int32(mod.ModuleID_System) || beat.Seq != int32(seq.SystemSeq_Heartbeat) {
				t.Fatal("expected the next heartbeat, not a replay")
			}
			sendRefusal(t, p, q, largeUID, draining)
			if err := <-done; !errors.Is(err, ErrMismatch) || errors.Is(err, ErrRejected) {
				t.Fatal("late refusal misattributed to heartbeat")
			}
			p.checkClosed(t, s)
		})
	}
}
