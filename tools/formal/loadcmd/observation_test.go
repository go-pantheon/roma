package loadcmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func TestObservedCommands(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"-prepare-observed", "-run", runID}, {"-load-observed", "-run", runID, "-index", "0"}} {
		h, ok := parse(args)
		if !ok || h.V != 3 {
			t.Fatal("observed entry unavailable")
		}
	}
	if _, ok := parse([]string{"-load-observed", "-run", runID, "-index", "1"}); ok {
		t.Fatal("second driver accepted")
	}
}

func TestObservedClockAndRecipe(t *testing.T) {
	t.Parallel()
	for _, cmd := range []string{"-prepare-observed", "-load-observed"} {
		args := []string{cmd, "-run", runID}
		if cmd == "-load-observed" {
			args = append(args, "-index", "0")
		}
		samples := 0
		code, r := driveVersion(t, 3, args, dependencies{}, func(m message) []byte {
			if samples < 4 {
				var q struct {
					Sample int   `json:"sample"`
					Unix   int64 `json:"unix_ns"`
				}
				if m.Op != "clock" || json.Unmarshal(m.Data, &q) != nil || q.Sample != samples || (samples == 0) != (q.Unix == 0) {
					t.Fatal("clock order")
				}
				samples++
				return reply(t, m, map[string]int{"sample": q.Sample})
			}
			if m.Op == "load" {
				return reply(t, m, inputs(1))
			}
			return reply(t, m, config())
		})
		if code != 1 || samples != 4 || r.Result != "FAIL" {
			t.Fatal("wrong recipe accepted")
		}
	}
}

func observedInputs(t *testing.T) (settings, []generator.Binding, map[int64]int64) {
	t.Helper()
	s := inputs(1)
	s.Plan = workload.Config{Profile: workload.G1, Readers: 256, Gates: 1, Protocol: workload.Mixed, Seed: 0x5031304731, FirstRoom: 1 << 40}
	p, err := workload.New(s.Plan)
	if err != nil {
		t.Fatal(err)
	}
	s.Rooms = nil
	for i, r := range p.Rooms() {
		s.Rooms = append(s.Rooms, observed(r.ID, ownerID+int64(i)))
	}
	s.Batch = batchID(runID, s.Plan, s.Rooms)
	readers, err := p.Part(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]generator.Binding, 256)
	rooms := map[int64]int64{}
	for _, r := range readers {
		peer := "10.1.2.3:7001"
		if r.Protocol == workload.WS {
			peer = "10.1.2.3:7002"
		}
		rows[r.Slot-1] = generator.Binding{Slot: r.Slot, UID: ownerID + 1000 + r.Slot, Connection: fmt.Sprintf("%032x", r.Slot), Protocol: string(r.Protocol), Peer: peer}
		rooms[r.Slot] = r.RoomID
	}
	return s, rows, rooms
}

func TestObservedRefusals(t *testing.T) {
	t.Parallel()
	s, rows, _ := observedInputs(t)
	j := job{pipe: &pipe{header: header{V: 3, Run: runID}}}
	d, err := j.configure(s)
	if err != nil || !d.validBindings(rows) {
		t.Fatal("valid G1 refused")
	}
	for _, change := range []func(*generator.Binding){
		func(b *generator.Binding) { b.Connection = rows[1].Connection },
		func(b *generator.Binding) { b.Connection = "00000000000000000000000000000000" },
		func(b *generator.Binding) { b.Connection = "invalid" },
		func(b *generator.Binding) { b.UID = rows[1].UID },
		func(b *generator.Binding) { b.UID = ownerID },
		func(b *generator.Binding) { b.Peer = "gate-a:7001" },
		func(b *generator.Binding) { b.Protocol = "invalid" },
		func(b *generator.Binding) { b.Slot = 2 },
	} {
		old := rows[0]
		change(&rows[0])
		if d.validBindings(rows) {
			t.Fatal("invalid binding")
		}
		rows[0] = old
	}
	s.Windows++
	if _, err = j.configure(s); err == nil {
		t.Fatal("extra window")
	}
	s.Windows--
	s.Parts = 2
	if _, err = j.configure(s); err == nil {
		t.Fatal("second partition")
	}
}

func TestObservedLoad(t *testing.T) {
	t.Parallel()
	s, rows, rooms := observedInputs(t)
	local := partitionFor(t, s, 0)
	load := func(ctx context.Context, _ generator.Config, _ *client.Credentials, h generator.Hooks) (generator.Report, error) {
		n := len(rows)
		r := generator.Report{Meter: local.meter, LoggedIn: n, Closed: n, Tail: n, TailOK: n, Warm: generator.Counts{Planned: 4 * local.planned, OK: 4 * local.planned}}
		if err := h.Ready(ctx, local.meter.Identity, rows); err != nil {
			return r, err
		}
		for _, w := range local.windows {
			if err := h.Observed(ctx, w, rooms); err != nil {
				return r, err
			}
			r.Sealed++
			r.Measured.OK += local.planned
			r.Measured.Planned += local.planned
		}
		return r, nil
	}
	for _, badAck := range []bool{true, false} {
		next := 0
		var readySum string
		code, r := driveVersion(t, 3, []string{"-load-observed", "-run", runID, "-index", "0"}, dependencies{keys: fakeKeys, load: load}, func(m message) []byte {
			switch m.Op {
			case "clock":
				return reply(t, m, clockReply{m.Seq - 1})
			case "load":
				return reply(t, m, s)
			case "ready":
				var q readyData
				if m.Seq != 6 || json.Unmarshal(m.Data, &q) != nil || len(q.Rows) != 256 || q.Rows[0] != rows[0] || q.Origin != s.Origin {
					t.Fatal("bad ready")
				}
				readySum = fmt.Sprintf("%x", sha256.Sum256(m.Data))
				if badAck {
					readySum = runID
				}
				return reply(t, m, readyAck{true, readySum})
			case "publish":
				if badAck {
					t.Fatal("published without ready")
				}
				sum := checkObservedWindow(t, m, next, readySum, local, rows, rooms)
				next++
				return reply(t, m, stored{true, next - 1, sum})
			case "finish":
				return reply(t, m, commit{true, s.Rooms})
			default:
				t.Fatal("unexpected operation")
			}
			return nil
		})
		if badAck && (code != 1 || next != 0) || !badAck && (code != 0 || next != 10 || r.Result != "CLIENT_OK") {
			t.Fatalf("unexpected result at %s", r.Stage)
		}
	}
}

func TestObservedClockAbort(t *testing.T) {
	t.Parallel()
	for _, eof := range []bool{true, false} {
		code, r := driveVersion(t, 3, []string{"-prepare-observed", "-run", runID}, dependencies{}, func(m message) []byte {
			if m.Seq != 1 || m.Op != "clock" {
				t.Fatal("continued after clock failure")
			}
			if eof {
				return nil
			}
			return reply(t, m, clockReply{1})
		})
		if code == 0 || r.Stage != "clock" {
			t.Fatal("invalid clock accepted")
		}
	}
}

func TestObservedActualCounts(t *testing.T) {
	t.Parallel()
	s, rows, rooms := observedInputs(t)
	j := job{pipe: &pipe{header: header{V: 3, Run: runID}}}
	d, err := j.configure(s)
	if err != nil {
		t.Fatal(err)
	}
	p := publication{Window: partitionFor(t, s, 0).windows[0]}
	if _, ok := d.observation(p, rooms); ok {
		t.Fatal("missing ready accepted")
	}
	d.readySum, d.bindings = runID, rows
	u := &p.Window.Users[0]
	u.OK, u.BusinessOK, u.WarmOK = 31, 26, 117
	p.Sum = windowSum(p.Window)
	got, ok := d.observation(p, rooms)
	if !ok || got.Observed.Rows[0] != (observedRow{1, rows[0].Connection, rooms[1], 26, 5, 117, 24}) {
		t.Fatal("planned counts substituted")
	}
	rooms[1] = s.Plan.FirstRoom + 257
	if _, ok := d.observation(p, rooms); ok {
		t.Fatal("control room accepted")
	}
}

func TestObservedPrepare(t *testing.T) {
	t.Parallel()
	s, _, _ := observedInputs(t)
	n := 0
	code, r := driveVersion(t, 3, []string{"-prepare-observed", "-run", runID}, dependencies{keys: fakeKeys, prepare: fakeSetup}, func(m message) []byte {
		switch m.Op {
		case "clock":
			return reply(t, m, clockReply{m.Seq - 1})
		case "prepare":
			if m.Seq != 5 || m.Driver != -1 {
				t.Fatal("incorrect clock barrier")
			}
			return reply(t, m, s.Plan)
		case "witness":
			n++
			return reply(t, m, s.Rooms[n-1])
		case "finish":
			return reply(t, m, commit{true, s.Rooms})
		default:
			t.Fatal("unexpected phase")
		}
		return nil
	})
	if code != 0 || r.Result != "PREPARED" || n != 257 {
		t.Fatal("missing prepare observation")
	}
}
func checkObservedWindow(t *testing.T, m message, next int, readySum string, local partition, rows []generator.Binding, rooms map[int64]int64) string {
	t.Helper()
	var p observedPublication
	if json.Unmarshal(m.Data, &p) != nil || p.Observed.Ready != readySum || p.Observed.Sum != p.Sum || p.Sum != windowSum(local.windows[next]) || p.Observed.Index != next || len(p.Observed.Rows) != 256 || p.Digest != digest(p.Observed) {
		t.Fatal("bad observed envelope")
	}
	warm := 0
	if next == 0 {
		warm = 4
	}
	for i, row := range p.Observed.Rows {
		if row != (observedRow{int64(i + 1), rows[i].Connection, rooms[int64(i+1)], 30, 6, 30 * warm, 6 * warm}) {
			t.Fatal("invalid actuals")
		}
	}
	return p.Sum
}
