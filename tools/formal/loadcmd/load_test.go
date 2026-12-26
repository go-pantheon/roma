package loadcmd

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func inputs(parts int) settings {
	now := time.Now()
	rooms := []fixture{observed(firstRoom+257, ownerID)}
	return settings{Plan: config(), Batch: batchID(runID, config(), rooms), Rooms: rooms, Parts: parts, Windows: 10,
		Login: now.Add(time.Minute).UnixNano(), Origin: now.Add(2 * time.Minute).UnixNano()}
}

func loadArgs(index int) []string {
	return []string{"-load", "-run", runID, "-index", strconv.Itoa(index)}
}

func TestLoadPreflight(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"batch", "old-run", "missing-control", "wrong-room", "duplicate", "closed", "invalid-parts", "expired", "too-soon", "short", "long", "burst"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s := inputs(2)
			switch mode {
			case "missing-control":
				s.Rooms = nil
			case "wrong-room":
				s.Rooms[0].Room++
			case "duplicate":
				s.Rooms = append(s.Rooms, s.Rooms[0])
			case "closed":
				s.Rooms[0].Open = false
			case "invalid-parts":
				s.Parts = 1
			case "expired":
				s.Login = 1
			case "too-soon":
				s.Origin = s.Login + 1
			case "short":
				s.Windows = 9
			case "long":
				s.Windows = 2881
			case "burst":
				s.Plan.Profile = workload.HBurst
				s.Plan.Gates = 2
				s.Plan.Readers = 4
			}
			s.Batch = batchID(runID, s.Plan, s.Rooms)
			if mode == "old-run" {
				s.Batch = batchID(strings.Repeat("f", 32), s.Plan, s.Rooms)
			}
			if mode == "batch" {
				s.Plan.Seed++
			}
			code, r := drive(t, loadArgs(1), dependencies{}, func(m message) []byte { return reply(t, m, s) })
			if code != 1 || r.Stage != "load" {
				t.Fatal("unsafe launch")
			}
		})
	}
}

type partition struct {
	config  workload.Config
	planned int64
	local   generator.Ready
	meter   windows.Config
	windows []windows.Window
}

// Use actual workload schedules and sealed histograms, without accounts or sockets.
func partitionFor(t *testing.T, s settings, index int) partition {
	t.Helper()
	p, err := workload.New(s.Plan)
	if err != nil {
		t.Fatal("plan")
	}
	readers, err := p.Part(index, s.Parts)
	if err != nil {
		t.Fatal("partition")
	}
	id := windows.Identity{Run: runID, Plan: strings.Repeat("b", 64), Driver: "load-" + strconv.Itoa(index), Origin: s.Origin, Warmup: generator.Warmup, Windows: s.Windows}
	id.Burst = s.Plan.Profile == workload.HBurst
	r := partition{config: s.Plan, local: generator.Ready{Identity: id, LoginOrigin: s.Login, Fixtures: [32]byte{9}}, meter: windows.Config{Identity: id}}
	for _, reader := range readers {
		r.planned += int64(reader.Planned())
		r.local.Logins = append(r.local.Logins, workload.Login{Slot: reader.Slot, UID: ownerID + reader.Slot})
		r.meter.UIDs = append(r.meter.UIDs, reader.Slot)
	}
	stream, err := windows.New(r.meter)
	if err != nil {
		t.Fatal("stream")
	}
	var seq int64
	for i := range s.Windows {
		start := generator.Warmup + time.Duration(i)*windows.Width
		n := 0
		for _, reader := range readers {
			events, err := reader.Events(start)
			if err != nil {
				t.Fatal("schedule")
			}
			for e := range events {
				seq++
				n++
				tk, err := stream.Begin(reader.Slot, meter.Slot{ID: seq, Group: e.Group, Due: e.Due})
				if err != nil || tk.Record(meter.Event{ID: seq, Sent: e.Due, End: e.Due + time.Millisecond, Outcome: "ok"}) != nil {
					t.Fatal("record")
				}
			}
		}
		w, err := stream.Seal(i, n)
		if err != nil || !w.Passed() {
			t.Fatal("seal")
		}
		if i == 0 {
			for j := range w.Users {
				w.Users[j].WarmBeat = 24
				w.Users[j].WarmOK = w.Users[j].Business * 4
			}
		}
		r.windows = append(r.windows, w)
	}
	if stream.Close() != nil {
		t.Fatal("close")
	}
	return r
}

func (r partition) load(ctx context.Context, c generator.Config, k *client.Credentials, h generator.Hooks) (generator.Report, error) {
	n := len(r.meter.UIDs)
	out := generator.Report{Meter: r.meter, LoggedIn: n, Closed: n, Tail: n, TailOK: n, Warm: generator.Counts{Planned: 4 * r.planned, OK: 4 * r.planned}}
	if k == nil || c.ServerID != 1 || c.Plan != r.config || c.Rooms[firstRoom+257].Owner != ownerID ||
		hex.EncodeToString(c.RunID[:]) != runID || c.LoginAt.UnixNano() != r.local.LoginOrigin || c.Origin.UnixNano() != r.local.Identity.Origin ||
		(c.Parts == 2) != (h.Join != nil) {
		return out, generator.ErrSetup
	}
	if h.Join != nil {
		peer, err := h.Join(ctx, r.local)
		if err != nil || len(peer.Logins) == 0 || peer.Logins[0].UID != ownerID+peer.Logins[0].Slot {
			return out, generator.ErrSetup
		}
	}
	for _, w := range r.windows {
		out.Sealed++
		peer, err := h.Publish(ctx, w)
		if err != nil || (peer != nil) != (c.Parts == 2) {
			return out, generator.ErrOutput
		}
		out.Measured.Planned += r.planned
		out.Measured.OK += r.planned
	}
	return out, nil
}

func (r partition) ready() ready {
	a := ready{Identity: r.local.Identity, Login: r.local.LoginOrigin, Fixtures: hex.EncodeToString(r.local.Fixtures[:])}
	for _, l := range r.local.Logins {
		a.Logins = append(a.Logins, login{Slot: l.Slot, UID: l.UID})
	}
	return a
}

func TestLoadPartitions(t *testing.T) {
	t.Parallel()
	for _, args := range []struct{ parts, index int }{{1, 0}, {2, 0}, {2, 1}} {
		t.Run(strconv.Itoa(args.parts)+"-"+strconv.Itoa(args.index), func(t *testing.T) {
			t.Parallel()
			checkPartition(t, inputs(args.parts), args.index)
		})
	}
}

func TestVisitorProfiles(t *testing.T) {
	t.Parallel()
	for _, profile := range []workload.Profile{workload.G1, workload.H, workload.HSpread, workload.HBurst, workload.S, workload.SSkew} {
		t.Run(string(profile), func(t *testing.T) {
			t.Parallel()
			s := inputs(2)
			s.Plan.Profile = profile
			s.Plan.Readers = 4
			if profile != workload.G1 {
				s.Plan.Gates = 2
			}
			if profile == workload.HBurst {
				s.Parts = 1
			}
			p, err := workload.New(s.Plan)
			if err != nil {
				t.Fatal("invalid profile")
			}
			s.Rooms = nil
			for _, room := range p.Rooms() {
				uid := int64(ownerID)
				if room.Kind != workload.Control {
					uid += 1000 + int64(len(s.Rooms))
				}
				s.Rooms = append(s.Rooms, observed(room.ID, uid))
			}
			s.Batch = batchID(runID, s.Plan, s.Rooms)
			checkPartition(t, s, 0)
		})
	}
}

func checkPartition(t *testing.T, s settings, index int) {
	t.Helper()
	parts := s.Parts
	local := partitionFor(t, s, index)
	peer := partitionFor(t, s, parts-1-index)
	var joined, finished bool
	next := 0
	code, res := drive(t, loadArgs(index), dependencies{keys: fakeKeys, load: local.load}, func(m message) []byte {
		if m.Driver != index {
			t.Fatal("wrong driver")
		}
		switch m.Op {
		case "load":
			return reply(t, m, s)
		case "join":
			var q ready
			if joined || parts != 2 || json.Unmarshal(m.Data, &q) != nil || !slices.Equal(q.Logins, local.ready().Logins) {
				t.Fatal("invalid login mapping")
			}
			joined = true
			return reply(t, m, peer.ready())
		case "publish":
			if (parts == 2) != joined {
				t.Fatal("publish before join")
			}
			a := ackWindow(t, m, next, local)
			next++
			if parts == 1 {
				return reply(t, m, a)
			}
			other := peer.windows[a.Index]
			return reply(t, m, paired{stored: a, Peer: publication{Window: other, Sum: windowSum(other)}})
		case "finish":
			if next != 10 {
				t.Fatal("early finish")
			}
			finished = true
			return reply(t, m, commit{Saved: true, Rooms: s.Rooms})
		}
		t.Fatal("unexpected operation")
		return nil
	})
	if code != 0 || res.Result != "CLIENT_OK" || res.Closed != len(local.meter.UIDs) || res.Sealed != 10 || !finished {
		t.Fatalf("partition failed at %s", res.Stage)
	}
}

func ackWindow(t *testing.T, m message, next int, local partition) stored {
	t.Helper()
	var q publication
	if json.Unmarshal(m.Data, &q) != nil || q.Window.Index != next || q.Sum != windowSum(local.windows[next]) ||
		q.Sum != windowSum(q.Window) || bytes.Contains(m.Data, []byte("1801439850948198")) {
		t.Fatal("raw window mismatch")
	}
	return stored{Saved: true, Index: next, Sum: q.Sum}
}

func TestRejectPeerAndReceiptDrift(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"uid", "owner", "slot", "driver", "origin", "fixtures", "eof", "not-saved", "bad-sum", "counter", "stale-index", "wrong-slot", "duplicate", "same-driver", "old-run", "no-peer"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s := inputs(2)
			local, peer := partitionFor(t, s, 0), partitionFor(t, s, 1)
			var prior []byte
			code, res := drive(t, loadArgs(0), dependencies{keys: fakeKeys, load: local.load}, func(m message) []byte {
				switch m.Op {
				case "load":
					return reply(t, m, s)
				case "join":
					a := peer.ready()
					switch mode {
					case "uid":
						a.Logins[0].UID = local.local.Logins[0].UID
					case "owner":
						a.Logins[0].UID = ownerID
					case "slot":
						a.Logins[0].Slot = local.local.Logins[0].Slot
					case "driver":
						a.Identity.Driver = "load-0"
					case "origin":
						a.Login++
					case "fixtures":
						a.Fixtures = ""
					}
					return reply(t, m, a)
				case "publish":
					return rejectWindow(t, m, mode, local, peer, &prior)
				}
				t.Fatal("finished without proof")
				return nil
			})
			if mode == "eof" {
				if code != 2 {
					t.Fatal("EOF must be pending")
				}
			} else if code != 1 || res.Result != "FAIL" {
				t.Fatal("invalid peer or persistence accepted")
			}
		})
	}
}

func rejectWindow(t *testing.T, m message, mode string, local, peer partition, prior *[]byte) []byte {
	t.Helper()
	var q publication
	if json.Unmarshal(m.Data, &q) != nil {
		t.Fatal("publish")
	}
	i := q.Window.Index
	if i > 0 {
		if mode != "duplicate" || i != 1 {
			t.Fatal("continued after failure")
		}
		return *prior
	}
	a := stored{Saved: true, Index: i, Sum: q.Sum}
	other := peer.windows[i]
	sum := windowSum(other)
	switch mode {
	case "eof":
		return nil
	case "not-saved":
		a.Saved = false
	case "bad-sum":
		a.Sum = "wrong"
	case "counter":
		other.Groups[0].OK--
	case "stale-index":
		other.Index++
	case "wrong-slot":
		other.Users[0].UID = ownerID
	case "same-driver":
		other = local.windows[i]
	case "old-run":
		other.Run = strings.Repeat("a", 32)
	case "no-peer":
		return reply(t, m, a)
	case "duplicate":
	default:
		t.Fatal("advanced after invalid join")
	}
	if mode != "counter" {
		sum = windowSum(other)
	}
	*prior = reply(t, m, paired{stored: a, Peer: publication{Window: other, Sum: sum}})
	return *prior
}

func TestSanitizedIncompleteRun(t *testing.T) {
	t.Parallel()
	s := inputs(1)
	calls := 0
	d := dependencies{keys: fakeKeys, load: func(context.Context, generator.Config, *client.Credentials, generator.Hooks) (generator.Report, error) {
		calls++
		return generator.Report{Failure: &generator.Point{Stage: "private-detail", Slot: ownerID}}, errors.New("private-detail")
	}}
	code, res := drive(t, loadArgs(0), d, func(m message) []byte {
		if m.Op != "load" {
			t.Fatal("retried failed run")
		}
		return reply(t, m, s)
	})
	if calls != 1 || code != 2 || res.Stage != "run" || res.Result != "PENDING" {
		t.Fatal("unknown outcome not preserved")
	}
}

func TestFinalChecks(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"threshold", "control", "totals", "close", "short", "warmup"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s := inputs(1)
			r := partitionFor(t, s, 0)
			if mode == "threshold" {
				missedHeartbeat(&r.windows[0])
			}
			d := dependencies{keys: fakeKeys, load: func(ctx context.Context, c generator.Config, k *client.Credentials, h generator.Hooks) (generator.Report, error) {
				out, err := r.load(ctx, c, k, h)
				switch mode {
				case "threshold":
					out.Failed++
					out.Measured.OK--
					out.Measured.MissedLate++
					return out, generator.ErrThreshold
				case "totals":
					out.Measured.OK--
				case "close":
					out.Closed--
				case "short":
					out.Sealed--
				case "warmup":
					out.Warm.OK++
				}
				return out, err
			}}
			next := 0
			code, res := drive(t, loadArgs(0), d, func(m message) []byte {
				switch m.Op {
				case "load":
					return reply(t, m, s)
				case "publish":
					ack := ackWindow(t, m, next, r)
					next++
					return reply(t, m, ack)
				case "finish":
					if mode == "control" {
						s.Rooms[0].Version++
					}
					return reply(t, m, commit{Saved: true, Rooms: s.Rooms})
				}
				t.Fatal("unexpected exchange")
				return nil
			})
			stage := map[string]string{"threshold": "threshold", "control": "finish"}[mode]
			if stage == "" {
				stage = "verify"
			}
			if code != 1 || res.Stage != stage || next != 10 {
				t.Fatal("premature success or missing evidence")
			}
		})
	}
}

func missedHeartbeat(w *windows.Window) {
	g := &w.Groups[0]
	g.Passed = false
	g.OK--
	g.MissedLate++
	g.Histogram[time.Millisecond]--
	g.Schedule[0]--
	g.OKSchedule[0]--
	for i, s := range g.Seconds {
		if s.Sent != 0 {
			g.Seconds[i].Sent--
			for _, hist := range []map[time.Duration]int{s.Schedule, s.OKSchedule, s.Histogram} {
				for k := range hist {
					hist[k]--
					if hist[k] == 0 {
						delete(hist, k)
					}
				}
			}
			if s.Sent == 1 {
				g.Seconds[i].MaxEnd = 0
			}
			g.Seconds[i].MissedLate++
			break
		}
	}
	for i, u := range w.Users {
		if u.Path == g.Group {
			w.Users[i].OK--
			break
		}
	}
}

func TestWarmAndTailCannotBeSubstituted(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"tail", "warm-timeout", "warm-missed"} {
		s := inputs(1)
		r := partitionFor(t, s, 0)
		d := dependencies{keys: fakeKeys, load: func(ctx context.Context, c generator.Config, k *client.Credentials, h generator.Hooks) (generator.Report, error) {
			out, err := r.load(ctx, c, k, h)
			switch mode {
			case "tail":
				out.TailOK--
			case "warm-timeout":
				out.Warm.Timeout++
				out.Warm.OK--
			case "warm-missed":
				out.Warm.MissedLate = out.Warm.Planned
				out.Warm.OK = 0
			}
			return out, err
		}}
		next := 0
		code, res := drive(t, loadArgs(0), d, func(m message) []byte {
			if m.Op == "load" {
				return reply(t, m, s)
			}
			if m.Op != "publish" {
				t.Fatal("premature finish")
			}
			a := ackWindow(t, m, next, r)
			next++
			return reply(t, m, a)
		})
		if code != 1 || res.Stage != "verify" {
			t.Fatal("unconfirmed warmup or tail")
		}
	}
}

func TestFailureFrame(t *testing.T) {
	t.Parallel()
	s := inputs(1)
	p, err := workload.New(s.Plan)
	if err != nil {
		t.Fatal(err)
	}
	readers, err := p.Part(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := readers[0]
	due := generator.Warmup + r.BeatPhase
	for _, tc := range []struct {
		outcome string
		err     error
		code    int
		result  string
	}{
		{"timeout", generator.ErrLate, 1, "FAIL"},
		{"mismatch", generator.ErrIdentity, 1, "FAIL"},
		{"duplicate", generator.ErrIdentity, 1, "FAIL"},
		{"disconnect", windows.ErrDisconnect, 2, "PENDING"},
	} {
		point := generator.Point{Stage: "exchange", Group: string(r.Protocol) + "/heartbeat", Outcome: tc.outcome, Late: errors.Is(tc.err, generator.ErrLate), Slot: r.Slot, ID: 25, Window: 0, Due: due, Sent: due, End: due + time.Second + 1}
		counts := generator.Counts{Planned: 120, Errors: 1}
		if point.Late {
			counts.Errors, counts.Timeout, counts.Late = 0, 1, 1
		}
		d := dependencies{keys: fakeKeys, load: func(context.Context, generator.Config, *client.Credentials, generator.Hooks) (generator.Report, error) {
			return generator.Report{Failure: &point, Measured: counts}, tc.err
		}}
		code, res := drive(t, loadArgs(0), d, func(m message) []byte {
			if m.Op != "load" {
				t.Fatal("unexpected followup")
			}
			return reply(t, m, s)
		})
		if code != tc.code || res.Result != tc.result || res.Failure == nil || *res.Failure != point || res.Measured != counts {
			t.Fatal(tc.outcome)
		}
	}
}
