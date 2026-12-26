package ownership

import (
	"crypto/sha256"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	playerv1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/protobuf/proto"
)

func signFrame(t testing.TB, frame Request) {
	t.Helper()
	e := frame.GetEnvelope()
	e.Digest = nil
	raw, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	e.Digest = sum[:]
}

func testFrame(t testing.TB, b *bindingv1.Envelope) *roomv1.TunnelRequest {
	t.Helper()
	e := Reply(b)
	e.CommandId = "one"
	e.DeadlineMs = time.Now().Add(15 * time.Second).UnixMilli()
	in := &roomv1.TunnelRequest{Envelope: e, Obj: 72, Data: []byte("join")}
	signFrame(t, in)
	return in
}

func TestEnvelopeAdmission(t *testing.T) {
	t.Parallel()
	b := Binding(17, "session", Token{7, "A", "a"})
	for _, tc := range []struct {
		name   string
		change func(*roomv1.TunnelRequest)
	}{
		{"subject", func(r *roomv1.TunnelRequest) { r.Envelope.Uid++ }},
		{"session", func(r *roomv1.TunnelRequest) { r.Envelope.Session = "other" }},
		{"epoch", func(r *roomv1.TunnelRequest) { r.Envelope.Epoch++ }},
		{"boot", func(r *roomv1.TunnelRequest) { r.Envelope.BootId = "B" }},
		{"activation", func(r *roomv1.TunnelRequest) { r.Envelope.ActivationId = "b" }},
		{"expired", func(r *roomv1.TunnelRequest) { r.Envelope.DeadlineMs = time.Now().UnixMilli() }},
		{"unbounded", func(r *roomv1.TunnelRequest) { r.Envelope.DeadlineMs = time.Now().Add(time.Hour).UnixMilli() }},
		{"bind", func(r *roomv1.TunnelRequest) { r.Envelope.Bind = true }},
		{"redirect", func(r *roomv1.TunnelRequest) { r.Envelope.RedirectBoot = "B" }},
		{"empty", func(r *roomv1.TunnelRequest) { r.Envelope.CommandId = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var w Window
			r := testFrame(t, b)
			tc.change(r)
			signFrame(t, r)
			if err := w.Accept(r, b); !errors.Is(err, ErrEnvelope) {
				t.Fatalf("unexpected admission: %v", err)
			}
			if err := w.Accept(testFrame(t, b), b); err != nil {
				t.Fatal(err)
			}
		})
	}
	var w Window
	r := testFrame(t, b)
	r.Obj++
	if err := w.Accept(r, b); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("accepted altered target: %v", err)
	}
	r.Obj--
	if err := w.Accept(r, b); err != nil {
		t.Fatal(err)
	}
	r.Data = []byte("leave")
	signFrame(t, r)
	if err := w.Accept(r, b); !errors.Is(err, ErrEnvelope) {
		t.Fatalf("reused ID with different input: %v", err)
	}
}

func TestConcurrentEnvelopeReplay(t *testing.T) {
	t.Parallel()
	b := Binding(17, "s", Token{7, "A", "a"})
	r := testFrame(t, b)
	const copies = 48
	var w Window
	var g sync.WaitGroup
	results := make(chan error, copies)
	for range copies {
		g.Go(func() { results <- w.Accept(r, b) })
	}
	g.Wait()
	close(results)
	n := 0
	for err := range results {
		if err == nil {
			n++
		} else if !errors.Is(err, ErrDuplicate) {
			t.Fatal(err)
		}
	}
	if n != 1 {
		t.Fatalf("accepted %d copies", n)
	}
}

func TestWindowBackpressure(t *testing.T) {
	t.Parallel()
	b := Binding(17, "s", Token{1, "B", "b"})
	var w Window
	for i := range maxCommands {
		req := &playerv1.TunnelRequest{Obj: 17, Envelope: Reply(b)}
		req.Envelope.CommandId = strconv.Itoa(i)
		req.Envelope.DeadlineMs = time.Now().Add(time.Second).UnixMilli()
		signFrame(t, req)
		if err := w.Accept(req, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Accept(testFrame(t, b), b); !errors.Is(err, ErrWindowFull) {
		t.Fatalf("evicted live entries: %v", err)
	}
	w.queue[0].until = 0
	if err := w.Accept(testFrame(t, b), b); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkAcceptEntityFrame(b *testing.B) {
	bind := Binding(17, "session", Token{1, "A", "a"})
	reqs := make([]Request, 1024)
	for i := range reqs {
		req := testFrame(b, bind)
		req.Envelope.CommandId = strconv.Itoa(i)
		signFrame(b, req)
		reqs[i] = req
	}
	b.ReportAllocs()
	b.ResetTimer()
	var w *Window
	for i := 0; i < b.N; i++ {
		if i%len(reqs) == 0 {
			w = &Window{}
		}
		if err := w.Accept(reqs[i%len(reqs)], bind); err != nil {
			b.Fatal(err)
		}
	}
}
