package ownership

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	playerv1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/protobuf/proto"
)

func roomFrame(t *testing.T, b *bindingv1.Envelope, id string, ttl time.Duration) *roomv1.TunnelRequest {
	t.Helper()
	e := Reply(b)
	e.CommandId = id
	e.DeadlineMs = time.Now().Add(ttl).UnixMilli()
	in := &roomv1.TunnelRequest{Envelope: e, Obj: 1}
	signFrame(t, in)
	return in
}

func TestReservedReadID(t *testing.T) {
	t.Parallel()
	b := Binding(17, "s", Token{})
	list := roomFrame(t, b, "rd1:s:1", time.Second)
	player := &playerv1.TunnelRequest{Envelope: Reply(b), Obj: 17}
	player.Envelope.CommandId = list.Envelope.CommandId
	player.Envelope.DeadlineMs = list.Envelope.DeadlineMs
	signFrame(t, player)
	for _, in := range []Request{list, player} {
		var w Window
		if err := w.Accept(in, b); !errors.Is(err, ErrEnvelope) {
			t.Errorf("%T: reserved read ID returned %v", in, err)
		}
	}
}

func checkAdmission(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("admission returned %v, want %v", got, want)
	}
}

func TestOrderedReadIdentity(t *testing.T) {
	t.Parallel()
	b := Binding(17, "s", Token{1, "A", "a"})
	var w Window
	for _, id := range []string{
		"rd1:", "rd1:s", "rd1:s:", "rd1:x:1", "rd1:s:0", "rd1:s:01", "rd1:s:+1",
		"rd1:s:-1", "rd1:s:1:2", "rd1:s: 1", "rd1:s:18446744073709551616",
	} {
		if err := w.AcceptRoom(roomFrame(t, b, id, time.Second), b, true); !errors.Is(err, ErrEnvelope) {
			t.Fatalf("bad ID %q: %v", id, err)
		}
	}
	in := roomFrame(t, b, "rd1:s:1", time.Second)
	checkAdmission(t, w.AcceptRoom(in, b, false), ErrEnvelope)
	checkAdmission(t, w.AcceptRoom(in, Binding(17, "s", Token{2, "A", "a"}), true), ErrEnvelope)
	checkAdmission(t, w.AcceptRoom(in, Binding(18, "s", TokenOf(b)), true), ErrEnvelope)
	checkAdmission(t, w.AcceptRoom(in, Binding(17, "other", TokenOf(b)), true), ErrEnvelope)
	in.Data = []byte("changed")
	checkAdmission(t, w.AcceptRoom(in, b, true), ErrEnvelope)
	in.Data = nil
	checkAdmission(t, w.AcceptRoom(in, b, true), nil)
	checkAdmission(t, w.AcceptRoom(in, b, false), ErrEnvelope)
	other := Binding(18, "s", TokenOf(b))
	checkAdmission(t, w.AcceptRoom(roomFrame(t, other, "rd1:s:1", time.Second), other, true), nil)

	latest := roomFrame(t, b, "rd1:s:18446744073709551615", time.Second)
	checkAdmission(t, w.AcceptRoom(latest, b, true), nil)
	checkAdmission(t, w.AcceptRoom(proto.CloneOf(latest), proto.CloneOf(b), true), ErrDuplicate)
	latest.Index++
	signFrame(t, latest)
	checkAdmission(t, w.AcceptRoom(latest, b, true), ErrEnvelope)
	checkAdmission(t, w.AcceptRoom(in, b, true), ErrEnvelope)
	checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "rd1:s:2", time.Second), b, true), ErrEnvelope)
}

func TestOrderedReadTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w Window
		b := Binding(17, "s", Token{1, "A", "a"})
		read := func(id string, ttl time.Duration) error {
			return w.AcceptRoom(roomFrame(t, b, id, ttl), b, true)
		}
		checkAdmission(t, read("rd1:s:9", 0), ErrEnvelope)
		checkAdmission(t, read("rd1:s:9", 30*time.Second+time.Millisecond), ErrEnvelope)
		checkAdmission(t, read("rd1:s:2", 30*time.Second), nil)
		if w.watermark != time.Now().UnixMilli() {
			t.Fatal("ordered admission did not advance the shared clock")
		}
		w.watermark++
		checkAdmission(t, read("rd1:s:3", time.Second), ErrEnvelope)
		checkAdmission(t, read("opaque", time.Second), ErrEnvelope)
		time.Sleep(30*time.Second - time.Millisecond)
		checkAdmission(t, read("rd1:s:1", time.Second), ErrEnvelope)
		checkAdmission(t, read("rd1:s:2", time.Millisecond), ErrDuplicate)
		time.Sleep(time.Millisecond)
		checkAdmission(t, read("rd1:s:1", time.Second), nil)
	})
}

func TestConcurrentOrderedRead(t *testing.T) {
	t.Parallel()
	var w Window
	b := Binding(17, "s", Token{1, "A", "a"})
	in := roomFrame(t, b, "rd1:s:1", 15*time.Second)
	results := make(chan error, 48)
	var wg sync.WaitGroup
	for range cap(results) {
		wg.Go(func() { results <- w.AcceptRoom(in, b, true) })
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else {
			checkAdmission(t, err, ErrDuplicate)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d copies", accepted)
	}
}

func TestRoomCommandRefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w Window
		b := Binding(17, "s", Token{1, "A", "a"})
		for i := 1; i <= 8193; i++ {
			in := roomFrame(t, b, "rd1:s:"+strconv.Itoa(i), time.Second)
			checkAdmission(t, w.AcceptRoom(in, b, true), nil)
		}
		legacy := roomFrame(t, b, "old-detail", 30*time.Second)
		checkAdmission(t, w.AcceptRoom(legacy, b, true), nil)
		for i := 1; i < 8192; i++ {
			checkAdmission(t, w.AcceptRoom(roomFrame(t, b, strconv.Itoa(i), time.Second), b, false), nil)
		}
		time.Sleep(30*time.Second - time.Millisecond)
		blocked := roomFrame(t, b, "write", 10*time.Second)
		checkAdmission(t, w.AcceptRoom(blocked, b, false), ErrWindowFull)
		checkAdmission(t, w.AcceptRoom(legacy, b, true), ErrDuplicate)
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "other", time.Second), b, true), ErrWindowFull)
		// A conflicting ID with a later deadline cannot raise the refusal floor.
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "old-detail", 20*time.Second), b, false), ErrEnvelope)
		reader := Binding(18, "r", TokenOf(b))
		checkAdmission(t, w.AcceptRoom(roomFrame(t, reader, "rd1:r:1", time.Second), reader, true), nil)

		time.Sleep(time.Millisecond)
		checkAdmission(t, w.AcceptRoom(proto.CloneOf(blocked), proto.CloneOf(b), false), ErrWindowFull)
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "lower", time.Second), b, false), ErrWindowFull)
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "fresh", 10*time.Second), b, false), nil)
		time.Sleep(10*time.Second - time.Millisecond)
		checkAdmission(t, w.AcceptRoom(blocked, b, false), ErrEnvelope)
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "next", time.Millisecond), b, false), nil)
	})
}

func TestRoomReadRefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w Window
		token := Token{1, "A", "a"}
		read := func(session, n string, ttl time.Duration) error {
			b := Binding(17, session, token)
			return w.AcceptRoom(roomFrame(t, b, "rd1:"+session+":"+n, ttl), b, true)
		}
		checkAdmission(t, read("active", "1", time.Second), nil)
		checkAdmission(t, read("old", "1", time.Second), nil)
		time.Sleep(time.Second)
		for i := 2; i < 1024; i++ {
			checkAdmission(t, read(strconv.Itoa(i), "1", time.Second), nil)
		}
		time.Sleep(29*time.Second - time.Millisecond)
		b := Binding(17, "new", token)
		blocked := roomFrame(t, b, "rd1:new:3", 10*time.Second)
		replay := func() error { return w.AcceptRoom(proto.CloneOf(blocked), proto.CloneOf(b), true) }
		checkAdmission(t, replay(), ErrReadWindowFull)
		checkAdmission(t, read("other", "1", time.Second), ErrReadWindowFull)
		tampered := roomFrame(t, b, "rd1:new:4", 20*time.Second)
		tampered.Index++
		checkAdmission(t, w.AcceptRoom(tampered, b, true), ErrEnvelope)
		checkAdmission(t, read("active", "2", time.Second), nil)
		checkAdmission(t, w.AcceptRoom(roomFrame(t, b, "write", time.Second), b, false), nil)

		// Only "old" expires. Registering "new" at 1 must not unblock 3.
		time.Sleep(time.Millisecond)
		checkAdmission(t, replay(), ErrReadWindowFull)
		checkAdmission(t, read("new", "1", 10*time.Second), nil)
		checkAdmission(t, replay(), ErrReadWindowFull)
		checkAdmission(t, read("other", "1", 20*time.Second), ErrReadWindowFull)
		checkAdmission(t, read("new", "2", 10*time.Second), nil)
		checkAdmission(t, read("active", "3", time.Second), nil)
		checkAdmission(t, replay(), ErrReadWindowFull)
		checkAdmission(t, read("new", "1", time.Second), ErrEnvelope)
		time.Sleep(10*time.Second - time.Millisecond)
		checkAdmission(t, replay(), ErrEnvelope)
		checkAdmission(t, read("new", "3", time.Millisecond), nil)
	})
}
