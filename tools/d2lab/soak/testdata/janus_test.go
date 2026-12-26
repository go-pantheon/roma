package room

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/janus/gen/api/client/message"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const tick = 40 * time.Millisecond

func create(p *peer, id, uid int64) *msg.RoomProto {
	p.t.Helper()
	created := new(msg.SCCreateRoom)
	p.call(id, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, created)
	when := created.GetRoom().GetBasic().GetCreatedAt()
	require.Positive(p.t, when)
	user := &msg.UserBasicProto{Id: strconv.FormatInt(uid, 10)}
	want := &msg.RoomProto{
		Basic:   &msg.RoomBasicProto{Id: id, Creator: user, RoomType: 4, CreatedAt: when},
		Members: map[int64]*msg.RoomMemberProto{uid: {User: user, JoinedAt: when}},
	}
	require.True(p.t, proto.Equal(created.Room, want), "create reply room=%d", id)
	return want
}

type reader struct {
	p     *peer
	want  *msg.RoomProto
	q     *pkt.Packet
	start time.Time
}

func (r *reader) send() {
	r.p.t.Helper()
	id := r.want.Basic.Id
	r.start = time.Now()
	r.q = r.p.request(id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: id})
	r.p.send(r.q)
}

func (r *reader) receive() time.Duration {
	r.p.t.Helper()
	got := new(msg.SCRoomDetail)
	r.p.expect(r.q, got)
	require.True(r.p.t, proto.Equal(r.want, got.Room), "detail room=%d conn=%d", r.q.RouteId, r.p.id)
	return time.Since(r.start)
}

func prepare(t *testing.T, g, h entry) []reader {
	t.Helper()
	owner, guest := g.login(t, 17, 1), h.login(t, 82, 2)
	hot := create(owner, 72, 17)
	join(owner, guest)
	member := guest.detail().Members[82]
	require.Positive(t, member.GetJoinedAt())
	hot.Members[82] = &msg.RoomMemberProto{User: &msg.UserBasicProto{Id: "82"}, JoinedAt: member.JoinedAt}
	return []reader{{p: owner, want: hot}, {p: guest, want: hot}}
}

func expand(t *testing.T, gates [2]entry, readers []reader, n int) []reader {
	t.Helper()
	for len(readers) < n {
		i := len(readers)
		uid := int64(100 + i)
		p := gates[i%2].login(t, uid, int32(i+1))
		readers = append(readers, reader{p: p, want: create(p, int64(70+2*i), uid)})
	}
	return readers
}

type rotation struct {
	elapsed time.Duration
	ok      bool
}

func (r rotation) valid() bool {
	return r.ok && r.elapsed > 0 && r.elapsed <= 2*time.Second
}

func cold(t *testing.T, g gateway, n int) rotation {
	t.Helper()
	start := time.Now()
	var login, createRoom, detail, closeRoom time.Duration
	id := int64(1000 + n)
	ok := t.Run("rotate", func(t *testing.T) {
		p := g.login(t, id, int32(id))
		login = time.Since(start)
		r := reader{p: p, want: create(p, id, id)}
		createRoom = time.Since(start) - login
		r.send()
		detail = r.receive()
		p.call(id, seq.RoomSeq_CloseRoom, &msg.CSCloseRoom{RoomId: id}, new(msg.SCCloseRoom))
		closeRoom = time.Since(start) - login - createRoom - detail
	})
	elapsed := time.Since(start)
	fmt.Printf("SOAK rotation=%d ok=%t total_us=%d login_us=%d create_us=%d detail_us=%d close_us=%d cleanup_us=%d\n",
		n, ok, elapsed.Microseconds(), login.Microseconds(), createRoom.Microseconds(), detail.Microseconds(),
		closeRoom.Microseconds(), (elapsed - login - createRoom - detail - closeRoom).Microseconds())
	return rotation{elapsed, ok}
}

func healthy(n, target int, elapsed, p99, worst time.Duration) bool {
	return float64(n)/elapsed.Seconds() >= 0.95*float64(target) && p99 <= 50*time.Millisecond && worst <= time.Second
}

func report(t *testing.T, w int, transport string, samples []time.Duration, elapsed time.Duration) {
	t.Helper()
	slices.Sort(samples)
	n := len(samples)
	require.Positive(t, n)
	at := func(p int) time.Duration { return samples[(n*p+99)/100-1] }
	target := width(w) * 25 / 2
	fmt.Printf("SOAK window=%d connections=%d transport=%s target_rps=%d actual_rps=%.3f n=%d errors=0 elapsed_ms=%d p50_us=%d p95_us=%d p99_us=%d max_us=%d\n",
		w, width(w), transport, target, float64(n)/elapsed.Seconds(), n, elapsed.Milliseconds(), at(50).Microseconds(), at(95).Microseconds(), at(99).Microseconds(), at(100).Microseconds())
	require.True(t, healthy(n, target, elapsed, at(99), at(100)), "window=%d transport=%s", w, transport)
}

func batch(readers []reader, samples *[2][]time.Duration) {
	for i := range readers {
		readers[i].send()
	}
	for i := range readers {
		lat := readers[i].receive()
		samples[i%2] = append(samples[i%2], lat)
	}
}

// A new login must not pause the unrelated readers. Join all subtests even
// if a hot request fails and ends the calling test via FailNow.
func pace(seconds int, rotate func(int), read func()) time.Duration {
	var rotations sync.WaitGroup
	defer rotations.Wait()
	start := time.Now()
	for sec := range seconds {
		if sec%10 == 0 {
			rotations.Go(func() { rotate(sec / 10) })
		}
		end := start.Add(time.Duration(sec+1) * time.Second)
		for next := end.Add(-time.Second); next.Before(end); next = next.Add(tick) {
			if time.Until(next) <= -tick {
				continue
			}
			time.Sleep(time.Until(next))
			read()
		}
	}
	time.Sleep(time.Until(start.Add(time.Duration(seconds) * time.Second)))
	return time.Since(start)
}

func exerciseWindow(t *testing.T, gates [2]entry, readers []reader, w, seconds int) {
	t.Helper()
	defer func() {
		if t.Failed() {
			fmt.Printf("SOAK aborted_window=%d errors_at_least=1\n", w)
		}
	}()
	var samples [2][]time.Duration
	results := make([]rotation, seconds/10)
	elapsed := pace(seconds, func(i int) {
		n := w*len(results) + i
		results[i] = cold(t, gates[n%2].gateway, n)
	}, func() { batch(readers, &samples) })
	var coldMax time.Duration
	for i, result := range results {
		require.True(t, result.valid(), "window=%d rotation=%d result=%+v", w, i, result)
		coldMax = max(coldMax, result.elapsed)
	}
	fmt.Printf("SOAK window=%d cold_rooms=%d logins=%d cold_max_us=%d errors=0\n", w, seconds/10, seconds/10, coldMax.Microseconds())
	report(t, w, "tcp", samples[0], elapsed)
	report(t, w, "ws", samples[1], elapsed)
	// The short pair's interceptor remembers every ID. Bound this test-only history at drained window boundaries.
	for _, g := range gates {
		g.faults.ids.Clear()
	}
}

func loadRooms(t *testing.T) {
	seconds, window := duration(t)
	raw, err := os.ReadFile("ready")
	require.NoError(t, err)
	var eps []endpoint
	require.NoError(t, json.Unmarshal(raw, &eps))
	require.Len(t, eps, 2)
	require.NotEqual(t, eps[0].Boot, eps[1].Boot)
	cipher := credentials(t)
	gates := [2]entry{launch(t, cipher, eps, false), launch(t, cipher, eps, true)}
	readers := expand(t, gates, prepare(t, gates[0], gates[1]), 4)
	var warm [2][]time.Duration
	for range 50 {
		batch(readers, &warm)
		time.Sleep(tick)
	}
	syncRoma(t, "warm", "measuring", nil)
	base := resource(t, "warm", footprint{}, footprint{96 << 20, 512, 128})
	start := time.Now()
	for w := range seconds / window {
		readers = expand(t, gates, readers, width(w))
		exerciseWindow(t, gates, readers, w, window)
		phase := strconv.Itoa(w)
		extra := int64(width(w) - 4)
		resource(t, phase, base, footprint{32<<20 + extra*(1<<20), 64 + 20*extra, 24 + 2*extra})
		syncRoma(t, "sample"+phase, "ack"+phase, nil)
	}
	elapsed := time.Since(start)
	fmt.Printf("SOAK measured_seconds=%.3f windows=%d rotations=%d\n", elapsed.Seconds(), seconds/window, seconds/10)
	require.GreaterOrEqual(t, elapsed, time.Duration(seconds)*time.Second)
	require.Less(t, elapsed, time.Duration(seconds)*time.Second*105/100)
}

func TestSoakJanus(t *testing.T) {
	t.Parallel()
	base := resource(t, "initial", footprint{}, footprint{96 << 20, 512, 128})
	ok := t.Run("traffic", loadRooms)
	require.True(t, ok)
	afterDrain(t, base)
}

func TestSoakRejects(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Reproduce the observed cold-path stall without delaying the test.
		var batches int
		var completed bool
		elapsed := pace(10, func(int) {
			time.Sleep(1917471 * time.Microsecond)
			completed = true
		}, func() { batches++ })
		require.True(t, completed)
		require.Equal(t, 250, batches)
		require.Equal(t, 10*time.Second, elapsed)
		// FailNow ends the hot goroutine with Goexit. The parent must
		// still wait for the independent connection to finish cleanup.
		done := make(chan struct{})
		completed = false
		go func() {
			defer close(done)
			pace(10, func(int) {
				time.Sleep(time.Second)
				completed = true
			}, runtime.Goexit)
		}()
		<-done
		require.True(t, completed)
	})
	require.True(t, rotation{2 * time.Second, true}.valid())
	require.False(t, rotation{2*time.Second + 1, true}.valid())
	require.False(t, rotation{time.Second, false}.valid())
	require.True(t, healthy(500, 50, 10*time.Second, time.Millisecond, time.Second))
	require.False(t, healthy(474, 50, 10*time.Second, time.Millisecond, time.Second))
	require.False(t, healthy(500, 50, 10*time.Second, 51*time.Millisecond, time.Second))
	require.False(t, healthy(500, 50, 10*time.Second, time.Millisecond, 2*time.Second))
	limit := footprint{32 << 20, 64, 24}
	for _, bad := range []footprint{{33 << 20, 0, 0}, {0, 65, 0}, {0, 0, 25}} {
		require.False(t, bad.within(limit))
	}
}
