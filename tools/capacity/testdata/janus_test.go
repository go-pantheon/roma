package room

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	binding "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const firstVisitor = 1000

type visitorCounts struct {
	boot, profile       string
	main                int
	hits, refused       []atomic.Int64
	ordered             []atomic.Uint64
	rejected, exhausted atomic.Int64
	invalid             atomic.Bool
	mu                  sync.Mutex
	rooms               map[int64]*binding.Envelope
	sessions            []string
	started             time.Time
}

func newVisitorCounts(boot, profile string, main, n int) *visitorCounts {
	return &visitorCounts{
		boot: boot, profile: profile, main: main,
		hits: make([]atomic.Int64, n), refused: make([]atomic.Int64, n), rooms: make(map[int64]*binding.Envelope), sessions: make([]string, n),
	}
}

func (c *visitorCounts) target(i int64) int64 {
	switch c.profile {
	case "spread":
		return 72 + 2*(i%16)
	case "hot":
		if i >= int64(c.main) {
			return 74
		}
	}
	return 72
}

func (c *visitorCounts) addVisitorStats(stats map[string]any) {
	successes, refusals := make([]int64, len(c.hits)), make([]int64, len(c.hits))
	for i := range c.hits {
		successes[i], refusals[i] = c.hits[i].Load(), c.refused[i].Load()
	}
	stats["by_uid_ok"], stats["by_uid_rejected"] = successes, refusals
	if c.ordered != nil {
		tails := make([]uint64, len(c.ordered))
		for i := range c.ordered {
			tails[i] = c.ordered[i].Load()
		}
		stats["by_uid_ordered"] = tails
	}
}

type countedStream struct {
	grpc.ClientStream
	counts  *visitorCounts
	bound   *binding.Envelope
	pending atomic.Pointer[intra.TunnelRequest]
}

func (counts *visitorCounts) intercept(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	s, err := open(ctx, desc, cc, method, opts...)
	if err != nil {
		return nil, err
	}
	return &countedStream{ClientStream: s, counts: counts}, nil
}

// The generator and owner each issue one command at a time per connection.
func (s *countedStream) SendMsg(m any) error {
	if q, ok := m.(*intra.TunnelRequest); ok {
		if !s.pending.CompareAndSwap(nil, proto.CloneOf(q)) {
			s.counts.invalid.Store(true)
			return errors.New("overlapping room commands")
		}
	}
	return s.ClientStream.SendMsg(m)
}

func (c *visitorCounts) bind(r *intra.TunnelResponse) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := r.Envelope
	if e.BootId != c.boot || e.Epoch <= 0 || e.ActivationId == "" || e.RedirectBoot != "" || e.Session == "" {
		return false
	}
	if c.profile == "" && (e.Epoch != 1 || r.Obj != 72) {
		return false
	}
	if e.Uid == 17 && r.Seq == int32(seq.RoomSeq_CreateRoom) {
		if c.rooms[r.Obj] != nil {
			return false
		}
		if len(c.rooms) == 0 {
			c.started = time.Now()
		}
		c.rooms[r.Obj] = proto.CloneOf(e)
		return true
	}
	if !sameT(c.rooms[r.Obj], e) || r.Seq != int32(seq.RoomSeq_RoomDetail) {
		return false
	}
	if e.Uid == 17 {
		return c.profile != "" && c.rooms[r.Obj].Session != e.Session
	}
	i := e.Uid - firstVisitor
	if i < 0 || i >= int64(len(c.hits)) || r.Obj != c.target(i) || c.sessions[i] != "" {
		return false
	}
	if c.profile != "" && time.Since(c.started) >= 30*time.Second {
		return false
	}
	c.sessions[i] = e.Session
	return true
}

func (s *countedStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	q := s.pending.Swap(nil)
	if err != nil {
		if st := status.Convert(err); st.Code() == codes.ResourceExhausted && st.Message() == "room command window full" && s.visitorDetail(q) {
			s.counts.exhausted.Add(1)
		}
		return err
	}
	r, ok := m.(*intra.TunnelResponse)
	if ok && !s.accept(q, r) {
		s.counts.invalid.Store(true)
		return errors.New("unexpected room identity or reply")
	}
	return nil
}

func (s *countedStream) visitorDetail(q *intra.TunnelRequest) bool {
	e := q.GetEnvelope()
	i := e.GetUid() - firstVisitor
	if i < 0 || i >= int64(len(s.counts.hits)) || !sameBinding(s.bound, e) || e.Bind || e.CommandId == "" ||
		q.Obj != s.counts.target(i) || int64(q.ConnId) != e.Uid || q.Mod != int32(mod.ModuleID_Room) || q.Seq != int32(seq.RoomSeq_RoomDetail) ||
		q.FragId != 0 || q.FragCount != 0 || q.FragIndex != 0 {
		return false
	}
	in := new(msg.CSRoomDetail)
	return proto.Unmarshal(q.Data, in) == nil && in.RoomId == q.Obj
}

// Only the acknowledgement carries the room token. Neither bind frame is a command.
func orderedBind(q *intra.TunnelRequest, r *intra.TunnelResponse) bool {
	e := r.Envelope
	if len(e.Session) > 128 || strings.Contains(e.Session, ":") {
		return false
	}
	hello := &binding.Envelope{Bind: true, Uid: e.Uid, Session: e.Session}
	ack := &binding.Envelope{Bind: true, Uid: e.Uid, Session: e.Session, BootId: e.BootId, Epoch: e.Epoch, ActivationId: e.ActivationId}
	return proto.Equal(q, &intra.TunnelRequest{Obj: r.Obj, Mod: r.Mod, Seq: r.Seq, Envelope: hello}) &&
		proto.Equal(r, &intra.TunnelResponse{Obj: q.Obj, Mod: q.Mod, Seq: q.Seq, Envelope: ack})
}

// The warmup is ordinal 1. Each visitor binds once, before its first detail.
func (s *countedStream) advanceOrdered(q, r *binding.Envelope) bool {
	i := q.Uid - firstVisitor
	if !s.bound.Bind || s.counts.sessions[i] != q.Session || q.RedirectBoot != "" || r.RedirectBoot != "" || len(q.CommandId) > 128 {
		return false
	}
	rest, ok := strings.CutPrefix(q.CommandId, "rd1:")
	if !ok {
		return false
	}
	session, digits, ok := strings.Cut(rest, ":")
	if !ok || session == "" || session != q.Session || digits == "" || digits[0] == '0' {
		return false
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	return err == nil && s.counts.ordered[i].CompareAndSwap(n-1, n)
}

func (s *countedStream) accept(q *intra.TunnelRequest, r *intra.TunnelResponse) bool {
	e := r.GetEnvelope()
	if e == nil || q.GetEnvelope() == nil || q.Obj != r.Obj || q.Envelope.Uid != e.Uid || q.Envelope.Session != e.Session || q.Mod != int32(mod.ModuleID_Room) {
		return false
	}
	if e.Bind {
		if s.counts.ordered != nil && !orderedBind(q, r) {
			return false
		}
		if s.bound != nil || !q.Envelope.Bind || q.Mod != r.Mod || q.Seq != r.Seq || !s.counts.bind(r) {
			return false
		}
		s.bound = proto.CloneOf(e)
		return true
	}
	if !sameBinding(s.bound, e) || !sameBinding(s.bound, q.Envelope) || e.CommandId == "" || e.CommandId != q.Envelope.CommandId ||
		q.Index != r.Index || q.ConnId != r.ConnId || r.FragId != 0 || r.FragCount != 0 || r.FragIndex != 0 {
		return false
	}
	if e.Uid == 17 {
		return r.Mod == q.Mod && r.Seq == q.Seq && r.ConnId == 17
	}
	if !s.visitorDetail(q) {
		return false
	}
	if r.Mod == int32(mod.ModuleID_System) && r.Seq == int32(seq.SystemSeq_ServerUnexpectedErr) {
		if s.counts.ordered != nil {
			return false
		}
		body := new(msg.SCServerUnexpectedErr)
		if s.counts.profile == "" || proto.Unmarshal(r.Data, body) != nil || !proto.Equal(body, &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: "room_command_window_full"}) {
			return false
		}
		s.counts.refused[e.Uid-firstVisitor].Add(1)
		s.counts.rejected.Add(1)
		return true
	}
	out := new(msg.SCRoomDetail)
	if r.Mod != q.Mod || r.Seq != q.Seq || proto.Unmarshal(r.Data, out) != nil || out.Code != msg.SCRoomDetail_Succeeded || out.GetRoom().GetBasic().GetId() != q.Obj {
		return false
	}
	if s.counts.ordered != nil && !s.advanceOrdered(q.Envelope, e) {
		return false
	}
	s.counts.hits[e.Uid-firstVisitor].Add(1)
	return true
}

func capacityClient(t *testing.T, ep endpoint, counts *visitorCounts) intra.TunnelServiceClient {
	t.Helper()
	d := roomDiscovery{instances: []*registry.ServiceInstance{ep.instance(t, 0)}}
	conn := dialGatewayConn(t, d, grpc.WithChainStreamInterceptor(counts.intercept))
	cc := conn.ClientConnInterface.(*grpc.ClientConn)
	cc.Connect()
	require.Eventually(t, func() bool { return cc.GetState() == connectivity.Ready }, 5*time.Second, 10*time.Millisecond)
	return NewClient(conn)
}

func TestCapacityJanus(t *testing.T) {
	t.Parallel()
	mode := os.Getenv("PAIR_MODE")
	require.Contains(t, []string{"memory", "real"}, mode)
	n, err := strconv.Atoi(os.Getenv("CAPACITY_CLIENTS"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 2)
	require.LessOrEqual(t, n, 128)
	var ep endpoint
	raw, err := os.ReadFile("ready")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &ep))
	cipher := credentials(t)
	profile, size, main := "", 1, n
	if mode == "real" {
		require.True(t, t.Run("identity", checkCapacityIdentity))
		require.Zero(t, n%2)
		profile = os.Getenv("CAPACITY_PROFILE")
		require.Contains(t, []string{"spread", "hot"}, profile)
		size = 16
		if profile == "hot" {
			size = 2
			n += 2
		}
	}
	counts := newVisitorCounts(ep.Boot, profile, main, n)
	if mode == "real" && os.Getenv("CAPACITY_ORDERED") == "1" {
		require.True(t, t.Run("ordered", checkCapacityOrdered))
		counts.ordered = make([]atomic.Uint64, n)
	}
	tcp := startGate(t, false, cipher, capacityClient(t, ep, counts))
	ws := startGate(t, true, cipher, capacityClient(t, ep, counts))
	times := make([]int64, size)

	require.True(t, t.Run("create", func(t *testing.T) {
		p := tcp.login(t, 17, 17)
		for i := range times {
			id := int64(72 + 2*i)
			created := new(msg.SCCreateRoom)
			p.call(id, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, created)
			times[i] = created.GetRoom().GetBasic().GetCreatedAt()
			require.Positive(t, times[i])
			require.True(t, proto.Equal(created.Room, ownerView(id, times[i])))
		}
	}))
	tokens := make([]string, n)
	for i := range tokens {
		data, err := proto.Marshal(&gate.AuthToken{
			AccountId: firstVisitor + int64(i), Color: "blue", ServerId: 1, Status: 1,
			Rand: rand.Text(), Timeout: time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, err)
		token, err := cipher.Encrypt(data)
		require.NoError(t, err)
		tokens[i] = base64.URLEncoding.EncodeToString(token)
	}
	config := map[string]any{"tcp": tcp.addr, "ws": ws.addr, "created": times[0], "tokens": tokens}
	if mode == "real" {
		config["profile"] = profile
		config["times"] = times
	}
	cfg, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("clients.tmp", cfg, 0600))
	require.NoError(t, os.Rename("clients.tmp", "clients.json"))
	sampleUntilStop(t, "janus")
	if mode == "real" {
		t.Run("recheck", func(t *testing.T) {
			p := tcp.login(t, 17, 17)
			for i, when := range times {
				id := int64(72 + 2*i)
				out := new(msg.SCRoomDetail)
				p.call(id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: id}, out)
				require.True(t, proto.Equal(out.Room, ownerView(id, when)))
			}
		})
	}
	var total int64
	for i := range counts.hits {
		hits := counts.hits[i].Load()
		require.Positive(t, hits, "missing visitor %d", i)
		total += hits
	}
	stats := map[string]any{"details": total, "visitors": int64(n)}
	if mode == "real" {
		counts.addVisitorStats(stats)
		stats["rejected"] = counts.rejected.Load()
		stats["exhausted"] = counts.exhausted.Load()
		counts.mu.Lock()
		stats["rooms"] = int64(len(counts.rooms))
		counts.mu.Unlock()
		require.Equal(t, int64(size), stats["rooms"])
	}
	report, err := json.Marshal(stats)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("counts.json", report, 0600))
	require.False(t, counts.invalid.Load(), "invalid room binding or command")
}

func ownerView(id, when int64) *msg.RoomProto {
	user := &msg.UserBasicProto{Id: "17"}
	return &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: id, RoomType: 4, CreatedAt: when, Creator: user}, Members: map[int64]*msg.RoomMemberProto{17: {User: user, JoinedAt: when}}}
}

// Exercise the same observer used by the live streams, without entering the measured counts.
func checkCapacityIdentity(t *testing.T) {
	c := newVisitorCounts("test", "hot", 2, 4)
	require.EqualValues(t, 72, c.target(1))
	require.EqualValues(t, 74, c.target(2))
	for _, i := range []int64{0, 2} {
		id := c.target(i)
		e := &binding.Envelope{Bind: true, Uid: 17, Session: "owner", Epoch: 3, BootId: "test", ActivationId: strconv.FormatInt(id, 10)}
		ack := &intra.TunnelResponse{Obj: id, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_CreateRoom), Envelope: e}
		require.True(t, c.bind(ack))
		e.Uid, e.Session, ack.Seq = firstVisitor+i, "first", int32(seq.RoomSeq_RoomDetail)
		e.Epoch++
		require.False(t, c.bind(ack))
		e.Epoch--
		e.ActivationId += "x"
		require.False(t, c.bind(ack))
		e.ActivationId = strconv.FormatInt(id, 10)
		require.True(t, c.bind(ack))
		s := countedStream{counts: c, bound: proto.CloneOf(e)}
		e.Session = "rebound"
		require.False(t, c.bind(ack))
		e.Session, e.Bind, e.CommandId = "first", false, "command"
		data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: id})
		require.NoError(t, err)
		q := &intra.TunnelRequest{Obj: id, Index: 2, Mod: ack.Mod, Seq: ack.Seq, ConnId: int32(e.Uid), Envelope: proto.CloneOf(e), Data: data}
		r := &intra.TunnelResponse{Obj: id, Index: 2, Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), ConnId: q.ConnId, Envelope: e}
		body := &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: "room_command_window_full"}
		r.Data, err = proto.Marshal(body)
		require.NoError(t, err)
		r.Obj = id + 2
		require.False(t, s.accept(q, r))
		r.Obj = id
		e.Session = "rebound"
		require.False(t, s.accept(q, r))
		e.Session = "first"
		require.True(t, s.accept(q, r))
		body.Seq++
		r.Data, err = proto.Marshal(body)
		require.NoError(t, err)
		require.False(t, s.accept(q, r))
	}
	require.EqualValues(t, 2, c.rejected.Load())
}

func TestCapacityObserver(t *testing.T) {
	t.Parallel()
	t.Run("legacy", checkCapacityIdentity)
	t.Run("ordered", checkCapacityOrdered)
}

func checkCapacityOrdered(t *testing.T) {
	c := newVisitorCounts("test", "hot", 2, 2)
	c.ordered = make([]atomic.Uint64, 2)
	owner := &binding.Envelope{Bind: true, Uid: 17, Session: "owner", Epoch: 3, BootId: "test", ActivationId: "room"}
	require.True(t, c.bind(&intra.TunnelResponse{Obj: 72, Seq: int32(seq.RoomSeq_CreateRoom), Envelope: owner}))
	bind := func(uid int64, session string) (*countedStream, bool) {
		s := &countedStream{counts: c}
		hello := &binding.Envelope{Bind: true, Uid: uid, Session: session}
		q := &intra.TunnelRequest{Obj: 72, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Envelope: hello}
		ack := proto.CloneOf(owner)
		ack.Uid, ack.Session = uid, session
		return s, s.accept(q, &intra.TunnelResponse{Obj: q.Obj, Mod: q.Mod, Seq: q.Seq, Envelope: ack})
	}
	_, ok := bind(firstVisitor, "a:b")
	require.False(t, ok)
	a, ok := bind(firstVisitor, "a")
	require.True(t, ok)
	_, ok = bind(firstVisitor, "rebound")
	require.False(t, ok)
	b, ok := bind(firstVisitor+1, "b")
	require.True(t, ok)

	data, err := proto.Marshal(&msg.CSRoomDetail{RoomId: 72})
	require.NoError(t, err)
	reply, err := proto.Marshal(&msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: ownerView(72, 1)})
	require.NoError(t, err)
	pair := func(s *countedStream, id string) (*intra.TunnelRequest, *intra.TunnelResponse) {
		e := proto.CloneOf(s.bound)
		e.Bind, e.CommandId = false, id
		q := &intra.TunnelRequest{Obj: 72, Index: 91, ConnId: int32(e.Uid), Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Envelope: e, Data: data}
		r := &intra.TunnelResponse{Obj: q.Obj, Index: q.Index, ConnId: q.ConnId, Mod: q.Mod, Seq: q.Seq, Envelope: proto.CloneOf(e), Data: reply}
		return q, r
	}
	for _, id := range []string{
		"opaque", "rd1:b:1", "rd1:a:", "rd1:a:0", "rd1:a:01", "rd1:a:+1", "rd1:a:1:2",
		"rd1:a:18446744073709551616", "rd1:a:2",
	} {
		require.False(t, a.accept(pair(a, id)), "accepted %q before warmup", id)
	}
	unregistered := &countedStream{counts: c, bound: proto.CloneOf(a.bound)}
	unregistered.bound.Session = "other"
	require.False(t, unregistered.accept(pair(unregistered, "rd1:other:1")))
	q, r := pair(a, "rd1:a:1")
	r.Envelope.CommandId = "rd1:a:2"
	require.False(t, a.accept(q, r))
	q, r = pair(a, "rd1:a:1")
	q.Envelope.Epoch++
	require.False(t, a.accept(q, r))
	q, r = pair(a, "rd1:a:1")
	r.Envelope.ActivationId = "other"
	require.False(t, a.accept(q, r))
	q, r = pair(a, "rd1:a:1")
	q.Envelope.RedirectBoot = "other"
	require.False(t, a.accept(q, r))
	q, r = pair(a, "rd1:a:1")
	r.Envelope.RedirectBoot = "other"
	require.False(t, a.accept(q, r))
	require.True(t, a.accept(pair(a, "rd1:a:1")))
	require.True(t, b.accept(pair(b, "rd1:b:1")))
	require.False(t, a.accept(pair(a, "rd1:a:1")))
	require.False(t, a.accept(pair(a, "rd1:a:3")))
	legacy := &countedStream{counts: newVisitorCounts("test", "hot", 2, 2), bound: a.bound}
	require.True(t, legacy.accept(pair(legacy, "opaque")))
	for _, reason := range []string{"room_read_window_full", "room_read_busy"} {
		q, r = pair(a, "rd1:a:2")
		r.Mod, r.Seq = int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerUnexpectedErr)
		r.Data, err = proto.Marshal(&msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: reason})
		require.NoError(t, err)
		require.False(t, a.accept(q, r))
		require.False(t, legacy.accept(q, r))
	}
	require.True(t, a.accept(pair(a, "rd1:a:2")))
	require.Zero(t, c.rejected.Load())
	require.Zero(t, legacy.counts.rejected.Load())
	require.Zero(t, legacy.counts.refused[0].Load())
	stats := make(map[string]any)
	legacy.counts.addVisitorStats(stats)
	require.NotContains(t, stats, "by_uid_ordered")
	c.addVisitorStats(stats)
	require.Equal(t, []int64{0, 0}, stats["by_uid_rejected"])
	require.Equal(t, []int64{2, 1}, stats["by_uid_ok"])
	require.Equal(t, []uint64{2, 1}, stats["by_uid_ordered"])
}
