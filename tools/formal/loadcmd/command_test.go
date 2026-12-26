package loadcmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/prepare"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

const (
	runID     = "1234567890abcdef1234567890abcdef"
	firstRoom = 36028797018963977
	ownerID   = 18014398509481985
)

func config() workload.Config {
	return workload.Config{Profile: workload.G0, Readers: 2, Gates: 1, Protocol: workload.Mixed, Seed: 9, FirstRoom: firstRoom}
}

func fakeKeys() (*client.Credentials, error) { return &client.Credentials{}, nil }

func fakeSetup(ctx context.Context, p *workload.Plan, _ *client.Credentials, witness prepare.Witness) ([]prepare.Receipt, error) {
	var confirmed []prepare.Receipt
	for i, room := range p.Rooms() {
		r, err := witness(ctx, room, ownerID+int64(i))
		if err != nil {
			return confirmed, err
		}
		confirmed = append(confirmed, r)
	}
	return confirmed, nil
}

func observed(id, uid int64) fixture {
	return fixture{Room: id, Owner: uid, Type: 4, Created: 100, Version: 1, Open: true, Sole: true, Directory: true}
}

type message = frame[json.RawMessage]

func reply(t *testing.T, m message, data any) []byte {
	t.Helper()
	b, err := json.Marshal(frame[any]{header: m.header, Data: data})
	if err != nil {
		t.Fatal("cannot encode fake reply")
	}
	return append(b, '\n')
}

// The controller closes its half of the pipe immediately after finish.
func drive(t *testing.T, args []string, d dependencies, respond func(message) []byte) (int, result) {
	t.Helper()
	return driveVersion(t, 2, args, d, respond)
}

func driveVersion(t *testing.T, version int, args []string, d dependencies, respond func(message) []byte) (int, result) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input, send := io.Pipe()
	recv, output := io.Pipe()
	defer func() { _ = send.Close(); _ = recv.Close() }()
	codes := make(chan int, 1)
	go func() {
		codes <- execute(ctx, args, input, output, d)
		_ = output.Close()
	}()
	var got result
	var seq int
	scan := bufio.NewScanner(recv)
	scan.Buffer(nil, maxLine)
	for scan.Scan() {
		seq++
		var m message
		if json.Unmarshal(scan.Bytes(), &m) != nil || m.V != version || m.Run != runID || m.Seq != seq || m.Tag == "" || got.Result != "" {
			t.Fatal("invalid output frame")
		}
		if m.Op == "result" {
			if !decode(m.Data, &got) || got.Result == "" || bytes.Contains(m.Data, []byte("private-detail")) ||
				bytes.Contains(m.Data, []byte("1801439850948198")) || bytes.Contains(m.Data, []byte("3602879701896")) {
				t.Fatal("bad terminal report")
			}
			continue
		}
		b := respond(m)
		if len(b) > 0 {
			if _, err := send.Write(b); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatal("controller write")
			}
		}
		if m.Op == "finish" || len(b) == 0 || b[len(b)-1] != '\n' {
			_ = send.Close()
		}
	}
	if scan.Err() != nil || got.Result == "" {
		t.Fatal("missing result")
	}
	return <-codes, got
}

func TestPrepareAllRooms(t *testing.T) {
	t.Parallel()
	c := config()
	c.Profile = workload.G1
	var rooms []fixture
	var finished bool
	code, r := drive(t, []string{"-prepare", "-run", runID}, dependencies{keys: fakeKeys, prepare: fakeSetup}, func(m message) []byte {
		if m.Driver != -1 || bytes.Contains(m.Data, []byte("p10000")) {
			t.Fatal("wrong role or account leaked")
		}
		switch m.Op {
		case "prepare":
			return reply(t, m, c)
		case "witness":
			var q roomQuery
			if json.Unmarshal(m.Data, &q) != nil || q.Owner != ownerID+int64(len(rooms)) || (q.Kind == workload.Control) != (len(rooms) == 256) {
				t.Fatal("room witness identity")
			}
			want := firstRoom + int64(len(rooms))
			if q.Kind == workload.Control {
				want = firstRoom + 257
			}
			if q.Room != want {
				t.Fatal("wrong room")
			}
			f := observed(q.Room, q.Owner)
			rooms = append(rooms, f)
			return reply(t, m, f)
		case "finish":
			var f completion
			if json.Unmarshal(m.Data, &f) != nil || f.Batch != batchID(runID, c, rooms) || len(rooms) != 257 {
				t.Fatal("incomplete preparation")
			}
			finished = true
			return reply(t, m, commit{Saved: true, Rooms: rooms})
		}
		t.Fatal("wrong phase")
		return nil
	})
	if code != 0 || r.Result != "PREPARED" || !finished {
		t.Fatal("did not prepare once")
	}
}

func TestRejectBadFramesBeforeCredentials(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"run", "driver", "version", "seq", "op", "tag", "duplicate", "unknown", "case", "missing", "null", "huge", "trailing", "truncated", "empty", "oversize", "preplayed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			called := false
			code, _ := drive(t, []string{"-prepare", "-run", runID}, dependencies{keys: func() (*client.Credentials, error) { called = true; return nil, errors.New("should not open") }}, func(m message) []byte {
				c := config()
				switch mode {
				case "run":
					m.Run = strings.Repeat("a", 32)
				case "driver":
					m.Driver = 0
				case "version":
					m.V++
				case "seq":
					m.Seq++
				case "op":
					m.Op = "load"
				case "tag":
					m.Tag = "stale"
				case "huge":
					c.Readers = 1_000_000_000
				case "empty":
					return nil
				case "oversize":
					return bytes.Repeat([]byte("x"), maxLine+1)
				}
				b := reply(t, m, c)
				switch mode {
				case "duplicate":
					return bytes.Replace(b, []byte(`"Seed":9`), []byte(`"Seed":9,"Seed":9`), 1)
				case "unknown":
					return bytes.Replace(b, []byte(`"Seed":9`), []byte(`"Seed":9,"extra":1`), 1)
				case "case":
					return bytes.Replace(b, []byte("Readers"), []byte("readers"), 1)
				case "missing":
					return bytes.Replace(b, []byte(`"Seed":9,`), nil, 1)
				case "null":
					return bytes.Replace(b, []byte(`"Seed":9`), []byte(`"Seed":null`), 1)
				case "trailing":
					return append(b[:len(b)-1], "{}\n"...)
				case "preplayed":
					return slices.Concat(b, b)
				case "truncated":
					return b[:len(b)-1]
				}
				return b
			})
			if code == 0 || called {
				t.Fatal("invalid input admitted")
			}
		})
	}
}

func TestWitnessRequired(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"wrong-owner", "missing-directory", "duplicate", "changed", "unsaved", "eof", "extra"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := observed(firstRoom+257, ownerID)
			var prev []byte
			code, _ := drive(t, []string{"-prepare", "-run", runID}, dependencies{keys: fakeKeys, prepare: fakeSetup}, func(m message) []byte {
				switch m.Op {
				case "prepare":
					return reply(t, m, config())
				case "witness":
					if mode == "wrong-owner" {
						f.Owner++
					}
					if mode == "missing-directory" {
						f.Directory = false
					}
					prev = reply(t, m, f)
					return prev
				case "finish":
					switch mode {
					case "wrong-owner", "missing-directory":
						t.Fatal("advanced after wrong witness")
					case "duplicate":
						return prev
					case "eof":
						return nil
					case "changed":
						f.Created++
					}
					b := reply(t, m, commit{Saved: mode != "unsaved", Rooms: []fixture{f}})
					if mode == "extra" {
						return slices.Concat(b, b)
					}
					return b
				}
				t.Fatal("unexpected phase")
				return nil
			})
			if code == 0 {
				t.Fatal("unconfirmed setup succeeded")
			}
		})
	}
}

func TestInvalidArgsAndBlockedPipe(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"-prepare"}, {"-prepare", "-run", strings.Repeat("0", 32)}, {"-load", "-run", runID}, {"-load", "-run", runID, "-index", "2"}, {"-load", "-run", runID, "-index", "0", "-prepare"}} {
		if Execute(t.Context(), args, io.NopCloser(strings.NewReader("")), io.Discard) != 3 {
			t.Fatal("accepted invalid arguments")
		}
	}
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer func() { _ = w.Close() }()
		start := time.Now()
		if execute(t.Context(), []string{"-prepare", "-run", runID}, r, io.Discard, dependencies{}) == 0 || time.Since(start) > time.Minute {
			t.Fatal("unbounded wait")
		}
	})
}

func TestControllerLostBetweenRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		lines, output := io.Pipe()
		defer func() { _ = lines.Close(); _ = w.Close() }()
		live := make(chan struct{})
		d := dependencies{keys: fakeKeys, prepare: func(ctx context.Context, _ *workload.Plan, _ *client.Credentials, _ prepare.Witness) ([]prepare.Receipt, error) {
			close(live)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		done := make(chan int, 1)
		go func() {
			done <- execute(t.Context(), []string{"-prepare", "-run", runID}, r, output, d)
			_ = output.Close()
		}()
		scan := bufio.NewScanner(lines)
		var m message
		if !scan.Scan() || json.Unmarshal(scan.Bytes(), &m) != nil {
			t.Fatal("missing request")
		}
		if _, err := w.Write(reply(t, m, config())); err != nil {
			t.Fatal("cannot feed plan")
		}
		<-live
		start := time.Now()
		_ = w.Close()
		if !scan.Scan() || <-done != 2 || time.Since(start) != 0 {
			t.Fatal("continued without controller")
		}
	})
}

func TestBlockedOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		lines, output := io.Pipe()
		defer func() { _ = lines.Close(); _ = w.Close() }()
		start := time.Now()
		code := execute(t.Context(), []string{"-prepare", "-run", runID}, r, output, dependencies{})
		if code != 2 || time.Since(start) != exchangeLimit {
			t.Fatal("blocked output was not bounded")
		}
	})
}
