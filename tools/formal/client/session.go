package client

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	pkt "github.com/go-pantheon/roma/gen/api/client/packet"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/gen/app/codec"
	"google.golang.org/protobuf/proto"
)

// ErrOutcomeUnknown means the server replied but did not confirm execution or rejection.
var ErrOutcomeUnknown = errors.New("operation outcome unknown")

var ErrDuplicate = errors.Join(ErrMismatch, errors.New("duplicate reply"))

type confirmedRejection string

// Only these correlated refusals leave the session usable. All match
// ErrRejected, but draining is not a room capacity signal.
const (
	ErrGatewayDraining       confirmedRejection = "gateway draining"
	ErrRoomCommandWindowFull confirmedRejection = "room_command_window_full"
	ErrRoomReadWindowFull    confirmedRejection = "room_read_window_full"
	ErrRoomReadBusy          confirmedRejection = "room_read_busy"
)

func (r confirmedRejection) Error() string { return string(r) }
func (r confirmedRejection) Unwrap() error { return ErrRejected }

// A Session owns exactly one connection generation and one outstanding exchange.
type Session struct {
	uid                        int64
	peer, protocol, connection string
	frames                     xnet.Codec
	key                        xnet.Cryptor
	setDeadline                func(time.Time) error
	closeConn                  func() error
	closed                     atomic.Bool
	mu                         sync.Mutex
	next                       int32
	pushes                     atomic.Uint64
}

func newSession(uid int64, frames xnet.Codec, deadline func(time.Time) error, closeConn func() error) *Session {
	return &Session{uid: uid, frames: frames, setDeadline: deadline, closeConn: sync.OnceValue(closeConn)}
}

func (s *Session) Endpoint() (protocol, peer, connection string) {
	return s.protocol, s.peer, s.connection
}
func (s *Session) UID() int64     { return s.uid }
func (s *Session) Pushes() uint64 { return s.pushes.Load() }
func (s *Session) Close() error {
	s.closed.Store(true)
	if s.closeConn() != nil {
		return ErrTransport
	}
	return nil
}

func (s *Session) fail(err error) error {
	return errors.Join(err, s.Close())
}

func (s *Session) Login(ctx context.Context, reconnect bool) error {
	out := new(msg.SCLogin)
	if err := s.exchange(ctx, mod.ModuleID_User, int32(seq.UserSeq_Login), s.uid, &msg.CSLogin{Reconnect: reconnect}, out); err != nil {
		return err
	}
	if out.Code != msg.SCLogin_Succeeded {
		return s.fail(ErrRejected)
	}
	uid, err := decodeID(out.User.GetBasic().GetId())
	if err != nil || uid != s.uid {
		return s.fail(ErrMismatch)
	}
	return nil
}

func nearNow(stamp int64) bool {
	now := time.Now().Unix()
	return stamp >= now-5 && stamp <= now+5
}

type replyPolicy uint8

const (
	strict replyPolicy = iota
	measured
)

func (s *Session) Heartbeat(ctx context.Context) error {
	return s.heartbeat(ctx, strict)
}

// MeasuredHeartbeat lets the tick owner classify an already-read reply by elapsed time.
func (s *Session) MeasuredHeartbeat(ctx context.Context) error {
	return s.heartbeat(ctx, measured)
}

func (s *Session) heartbeat(ctx context.Context, policy replyPolicy) error {
	out := new(msg.SCHeartbeat)
	if err := s.roundTrip(ctx, policy, mod.ModuleID_System, int32(seq.SystemSeq_Heartbeat), s.uid, &msg.CSHeartbeat{ClientTime: time.Now().Unix()}, out); err != nil {
		return err
	}
	if out.Code != msg.SCHeartbeat_Succeeded {
		return s.fail(ErrRejected)
	}
	if !nearNow(out.ServerTime) {
		return s.fail(ErrMismatch)
	}
	return nil
}

// Room checks framing and routing. The caller checks the operation-specific result.
func (s *Session) Room(ctx context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	if id < 0 || (id == 0) != (op == seq.RoomSeq_RoomList) {
		return s.fail(ErrMismatch)
	}
	if req, ok := in.(interface{ GetRoomId() int64 }); ok && req.GetRoomId() != id {
		return s.fail(ErrMismatch)
	}
	return s.exchange(ctx, mod.ModuleID_Room, int32(op), id, in, out)
}

// MeasuredRoomDetail is restricted to a single visitor read. No session mode survives the call.
func (s *Session) MeasuredRoomDetail(ctx context.Context, id int64, out *msg.SCRoomDetail) error {
	if id <= 0 || out == nil {
		return s.fail(ErrMismatch)
	}
	return s.roundTrip(ctx, measured, mod.ModuleID_Room, int32(seq.RoomSeq_RoomDetail), id, &msg.CSRoomDetail{RoomId: id}, out)
}

func (s *Session) exchange(ctx context.Context, module mod.ModuleID, op int32, route int64, in, out proto.Message) error {
	return s.roundTrip(ctx, strict, module, op, route, in, out)
}

func (s *Session) roundTrip(ctx context.Context, policy replyPolicy, module mod.ModuleID, op int32, route int64, in, out proto.Message) (err error) {
	if !s.mu.TryLock() {
		return errors.New("request in flight")
	}
	defer s.mu.Unlock()
	if s.closed.Load() {
		return ErrTransport
	}
	handshake := module == mod.ModuleID_System && op == int32(seq.SystemSeq_Handshake)
	if handshake != (s.key == nil) || !handshake && s.next <= 0 {
		return s.fail(ErrMismatch)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	// Measured ticks keep the socket deadline but can finish validating a frame
	// already read. Explicit cancellation still interrupts both paths.
	stop := context.AfterFunc(ctx, func() {
		if policy != measured || errors.Is(ctx.Err(), context.Canceled) {
			_ = s.Close()
		}
	})
	defer func() {
		stop()
		// Correlation failures take precedence over the clock, including duplicates.
		if !errors.Is(err, ErrMismatch) {
			cause := ctx.Err()
			switch {
			case errors.Is(cause, context.Canceled):
				err = context.Canceled
			case policy != measured || errors.Is(err, ErrTransport):
				if cause != nil || !time.Now().Before(deadline) {
					err = context.DeadlineExceeded
				}
			}
		}
		if _, rejected := errors.AsType[confirmedRejection](err); err != nil && !rejected {
			err = s.fail(err)
		}
	}()
	if ctx.Err() != nil || s.setDeadline(deadline) != nil {
		return ErrTransport
	}
	data, err := proto.Marshal(in)
	if err != nil {
		return ErrMismatch
	}
	q := &pkt.Packet{Mod: int32(module), Seq: op, Index: s.next, RouteId: route, Data: data}
	if err = s.write(q); err != nil {
		return err
	}
	if !handshake {
		s.next++
	}
	return s.receive(ctx, q, out)
}

func (s *Session) receive(ctx context.Context, q *pkt.Packet, out proto.Message) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r, err := s.read()
		if err != nil {
			return err
		}
		if s.key != nil && r.Index == 0 && codec.IsPushSC(mod.ModuleID(r.Mod), r.Seq) {
			if r.Obj != s.uid || r.RouteId != s.uid {
				return ErrMismatch
			}
			if _, err := codec.UnmarshalSCPacket(r); err != nil {
				return ErrMismatch
			}
			s.pushes.Add(1)
			continue
		}
		return decodeReply(q, r, out)
	}
}

func decodeReply(q, r *pkt.Packet, out proto.Message) error {
	obj := q.RouteId
	if q.Mod == int32(mod.ModuleID_Room) && q.Seq == int32(seq.RoomSeq_RoomList) {
		obj = 1
	}
	if r.Index > 0 && r.Index < q.Index && r.ConnId == q.ConnId && r.Obj == obj && r.Mod == q.Mod && r.Seq == q.Seq && r.RouteId == q.RouteId {
		return ErrDuplicate
	}
	if r.Index != q.Index || r.ConnId != q.ConnId || r.Obj != obj {
		return ErrMismatch
	}
	// Only a normal list reply restores route 0. System refusals use the
	// normalized target for both Obj and RouteId, including 1 for lists.
	if r.Mod == int32(mod.ModuleID_System) && r.Seq == int32(seq.SystemSeq_ServerUnexpectedErr) {
		if q.Index <= 0 || r.RouteId != obj {
			return ErrMismatch
		}
		return serverError(q, r.Data)
	}
	if r.Mod != q.Mod || r.Seq != q.Seq || r.RouteId != q.RouteId || proto.Unmarshal(r.Data, out) != nil {
		return ErrMismatch
	}
	return nil
}

func serverError(q *pkt.Packet, data []byte) error {
	var body msg.SCServerUnexpectedErr
	if proto.Unmarshal(data, &body) != nil || body.Mod != q.Mod || body.Seq != q.Seq {
		return ErrMismatch
	}
	reason := confirmedRejection(body.Msg)
	// Existing heartbeats pass through a draining gateway. User.Login is
	// the only player business command sent by this client.
	if q.Mod == int32(mod.ModuleID_User) && q.Seq == int32(seq.UserSeq_Login) && q.RouteId > 0 && reason == ErrGatewayDraining {
		return reason
	}
	if q.Mod != int32(mod.ModuleID_Room) {
		return ErrOutcomeUnknown
	}
	if q.Seq == int32(seq.RoomSeq_RoomList) {
		if q.RouteId == 0 && reason == ErrGatewayDraining {
			return reason
		}
		return ErrOutcomeUnknown
	}
	if q.RouteId <= 0 {
		return ErrOutcomeUnknown
	}
	switch reason {
	case ErrGatewayDraining, ErrRoomCommandWindowFull:
		// Neither reason applies to pushes or unknown room operations.
		if _, err := codec.UnmarshalCSRoom(q.Seq, q.Data); err == nil {
			return reason
		}
	case ErrRoomReadWindowFull, ErrRoomReadBusy:
		if q.Seq == int32(seq.RoomSeq_RoomDetail) {
			return reason
		}
	}
	return ErrOutcomeUnknown
}

func (s *Session) write(q *pkt.Packet) error {
	data, err := proto.Marshal(q)
	if err != nil {
		return ErrMismatch
	}
	if s.key != nil {
		data, err = s.key.Encrypt(data)
		if err != nil {
			return ErrTransport
		}
	}
	if s.frames.Encode(data) != nil {
		return ErrTransport
	}
	return nil
}

func (s *Session) read() (*pkt.Packet, error) {
	frame, free, err := s.frames.Decode()
	if err != nil {
		return nil, ErrTransport
	}
	defer free()
	var data []byte = frame
	if s.key != nil {
		data, err = s.key.Decrypt(data)
		if err != nil {
			return nil, ErrMismatch
		}
	}
	r := new(pkt.Packet)
	if proto.Unmarshal(data, r) != nil || r.FragId != 0 || r.FragIndex != 0 || r.FragCount != 0 {
		return nil, ErrMismatch
	}
	if r.Compress {
		reader, err := zlib.NewReader(bytes.NewReader(r.Data))
		if err != nil {
			return nil, ErrMismatch
		}
		const limit = 4 << 20
		r.Data, err = io.ReadAll(io.LimitReader(reader, limit+1))
		if reader.Close() != nil || err != nil || len(r.Data) > limit {
			return nil, ErrMismatch
		}
		r.Compress = false
	}
	return r, nil
}
