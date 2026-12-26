package workload_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/formal/workload"
)

func events(t *testing.T, r workload.Reader, start time.Duration) []workload.Event {
	t.Helper()
	seq, err := r.Events(start)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Collect(seq)
}

func TestHotPairsAndIndependentColdTraffic(t *testing.T) {
	t.Parallel()
	for _, profile := range []workload.Profile{workload.H, workload.HSpread, workload.HBurst} {
		for _, n := range []int{4, 8, 16, 32, 64, 128} {
			checkHot(t, profile, n)
		}
	}
}

func checkHot(t *testing.T, profile workload.Profile, n int) {
	t.Helper()
	p := plan(t, config(profile, n, 2))
	rooms := p.Rooms()
	if len(rooms) != 3 || rooms[0].Kind != workload.Hot || rooms[1].Kind != workload.Cold ||
		rooms[2].Kind != workload.Control || rooms[1].ID == rooms[2].ID || rooms[1].ID == base || rooms[2].ID == base || rooms[1].ID%4 != base%4 {
		t.Fatal("bad hot, cold or control fixture")
	}
	hot := map[path]int{}
	phases := map[time.Duration]int{}
	cold := map[time.Duration]int{}
	for _, r := range part(t, p, 0, 1) {
		if r.Kind == workload.Hot && r.RoomID == base {
			hot[path{r.Gate, r.Protocol}]++
		} else if r.Kind != workload.Cold || r.RoomID != rooms[1].ID {
			t.Fatal("unexpected target")
		}
		for _, e := range events(t, r, 0) {
			if e.Op == workload.Heartbeat {
				continue
			}
			if e.RoomID != r.RoomID {
				t.Fatal("key drift")
			}
			if r.Kind == workload.Cold {
				cold[e.Due]++
			} else {
				phases[e.Due]++
			}
		}
	}
	for gate := range 2 {
		for _, protocol := range []workload.Protocol{workload.TCP, workload.WS} {
			if hot[path{gate, protocol}] != n/4 {
				t.Fatal("H needs both protocols on both gates")
			}
		}
	}
	if len(cold) != 300 {
		t.Fatal("wrong H cold rate")
	}
	for i := range 300 {
		if cold[time.Duration(i)*100*time.Millisecond] != 1 {
			t.Fatal("cold phase gap")
		}
	}
	checkPhases(t, profile, n, phases)
}

func checkPhases(t *testing.T, profile workload.Profile, n int, phases map[time.Duration]int) {
	t.Helper()
	hz, batch := 1, 1
	if profile == workload.H {
		hz = 25
	}
	if profile == workload.HBurst {
		batch = n
	}
	period := time.Second / time.Duration(hz)
	if len(phases) != 30*hz*n/batch {
		t.Fatal("wrong H hot rate")
	}
	for i := range 30 * hz {
		for j := range n / batch {
			at := time.Duration(i)*period + time.Duration(j)*period/time.Duration(n)
			if phases[at] != batch {
				t.Fatal("wrong spread or burst")
			}
		}
	}
}

func TestWindowTimeline(t *testing.T) {
	t.Parallel()
	const start = 24*time.Hour - 30*time.Second
	for _, c := range []workload.Config{config(workload.G0, 16, 1), config(workload.G1, 32, 1), config(workload.S, 32, 4),
		config(workload.SSkew, 32, 4), config(workload.H, 8, 2), config(workload.HBurst, 8, 2), config(workload.HSpread, 8, 2)} {
		phases := map[time.Duration]bool{}
		for _, r := range part(t, plan(t, c), 0, 1) {
			checkTimeline(t, r, start)
			phases[r.BeatPhase] = true
		}
		if len(phases) < c.Readers/2 {
			t.Fatal("beats synchronized")
		}
	}
}

func checkTimeline(t *testing.T, r workload.Reader, start time.Duration) {
	t.Helper()
	gate, protocol := r.Endpoint()
	if gate != []string{"gate-a", "gate-b", "gate-c", "gate-d"}[r.Gate] || protocol != string(r.Protocol) {
		t.Fatal("client path changed")
	}
	list := events(t, r, start)
	last := start - 1
	beat, detail := start+r.BeatPhase, start+r.DetailPhase
	beats, details := 0, 0
	for _, e := range list {
		if e.Due <= last || e.Due >= start+30*time.Second {
			t.Fatal("outside window or collision")
		}
		last = e.Due
		switch e.Op {
		case workload.Heartbeat:
			if e.Due != beat || e.RoomID != 0 || e.Group != protocol+"/heartbeat" {
				t.Fatal("wrong heartbeat")
			}
			beat += 5 * time.Second
			beats++
		case workload.Detail:
			if e.Due != detail || e.RoomID <= 0 || e.RoomID != r.RoomID || e.Group != protocol+"/detail/"+string(r.Kind) {
				t.Fatal("wrong detail")
			}
			detail += r.DetailPeriod
			details++
		default:
			t.Fatal("non-read event")
		}
	}
	if beats != 6 || len(list) != r.Planned() || r.Kind == workload.Idle && details != 0 || r.Kind != workload.Idle && detail < start+30*time.Second {
		t.Fatal("partial timeline")
	}
}

func TestIteratorStopsAndRestarts(t *testing.T) {
	t.Parallel()
	r := part(t, plan(t, config(workload.H, 4, 2)), 0, 1)[0]
	for _, at := range []time.Duration{-1, time.Second, math.MaxInt64} {
		if _, err := r.Events(at); err == nil {
			t.Fatal("invalid window origin")
		}
	}
	seq, err := r.Events(0)
	if err != nil {
		t.Fatal(err)
	}
	for range seq {
		break
	}
	if len(slices.Collect(seq)) != 756 {
		t.Fatal("iteration retained a cursor")
	}
}

func TestInvalidSchedulesFailBeforeIteration(t *testing.T) {
	t.Parallel()
	r := part(t, plan(t, config(workload.G1, 2, 1)), 0, 1)[0]
	collision, overflow, missing := r, r, r
	collision.BeatPhase = collision.DetailPhase
	overflow.DetailPeriod = math.MaxInt64
	missing.RoomID = 0
	for _, bad := range []workload.Reader{{}, collision, overflow, missing} {
		if _, err := bad.Events(0); err == nil {
			t.Fatal("unsafe event schedule")
		}
	}
}

func logins(readers []workload.Reader, offset int64) []workload.Login {
	values := make([]workload.Login, len(readers))
	for i, r := range readers {
		values[i] = workload.Login{Slot: r.Slot, UID: offset - r.Slot}
	}
	slices.Reverse(values)
	return values
}

func TestBindWithoutUIDOrderingOrReuse(t *testing.T) {
	t.Parallel()
	p := plan(t, config(workload.H, 8, 2))
	a, b := part(t, p, 0, 2), part(t, p, 1, 2)
	for _, offset := range []int64{1 << 54, math.MaxInt64} {
		x, y := logins(a, offset), logins(b, offset)
		roster, err := p.Bind(x, y)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range part(t, p, 0, 1) {
			got, ok := roster.Lookup(offset - r.Slot)
			if !ok || r != got {
				t.Fatal("UID changed logical assignment")
			}
		}
		if _, ok := roster.Lookup(0); ok {
			t.Fatal("unknown identity")
		}
		if _, err = p.Bind(y, x); err == nil {
			t.Fatal("wrong driver")
		}
		if _, err = p.Bind(x, y[1:]); err == nil {
			t.Fatal("missing login")
		}
		for _, bad := range []workload.Login{{Slot: x[0].Slot, UID: y[0].UID}, {Slot: y[0].Slot, UID: x[0].UID},
			{Slot: x[0].Slot, UID: 0}, {Slot: x[0].Slot, UID: -1}, {Slot: x[1].Slot, UID: x[0].UID}, {Slot: 0, UID: x[0].UID}} {
			z := slices.Clone(x)
			z[0] = bad
			if _, err = p.Bind(z, y); err == nil {
				t.Fatal("bad slot/UID admitted")
			}
		}
	}
}

// Replay the independent meter's wire shape, including the NUL terminator.
func observed(t *testing.T, r workload.Reader, start time.Duration, duplicate bool) workload.Coverage {
	t.Helper()
	list := events(t, r, start)
	if duplicate {
		list[1] = list[0]
	}
	var data []byte
	for _, e := range list {
		data = binary.BigEndian.AppendUint64(data, uint64(e.Due))
		data = append(data, e.Group...)
		data = append(data, 0)
	}
	digest := sha256.Sum256(data)
	n := len(list)
	return workload.Coverage{UID: r.Slot, Digest: hex.EncodeToString(digest[:]), Planned: n, OK: n, Business: n - 6, BusinessOK: n - 6}
}

func TestCoverageRejectsConservedTotalsWithWrongUsersOrTimes(t *testing.T) {
	t.Parallel()
	const start = 2 * time.Minute
	p := plan(t, config(workload.G1, 4, 1))
	a, b := part(t, p, 0, 2), part(t, p, 1, 2)
	roster, err := p.Bind(logins(a, base), logins(b, base))
	if err != nil {
		t.Fatal(err)
	}
	x := []workload.Coverage{observed(t, a[0], start, false), observed(t, a[1], start, false)}
	y := []workload.Coverage{observed(t, b[1], start, false), observed(t, b[0], start, false)}
	if err := roster.CheckWindow(start, x, y); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]workload.Coverage{nil, x[:1], y, {x[0], x[0]}, {observed(t, a[0], start, true), x[1]}} {
		if roster.CheckWindow(start, bad, y) == nil {
			t.Fatal("missing, duplicate, foreign or shifted evidence")
		}
	}
	if roster.CheckWindow(start+30*time.Second, x, y) == nil || roster.CheckWindow(start, x) == nil {
		t.Fatal("wrong window or missing driver")
	}
	for _, change := range []func(*workload.Coverage){
		func(v *workload.Coverage) { v.OK = 6; v.BusinessOK = 0 },
		func(v *workload.Coverage) { v.OK = v.BusinessOK },
		func(v *workload.Coverage) { v.OK++ },
		func(v *workload.Coverage) { v.BusinessOK++ },
		func(v *workload.Coverage) { v.Business-- },
		func(v *workload.Coverage) { v.Planned++ },
		func(v *workload.Coverage) { v.UID = base },
	} {
		z := slices.Clone(x)
		change(&z[0])
		if roster.CheckWindow(start, z, y) == nil {
			t.Fatal("invalid coverage accepted")
		}
	}
}

func TestHeartbeatOnlyMustProveLiveness(t *testing.T) {
	t.Parallel()
	p := plan(t, config(workload.G0, 2, 1))
	rr := part(t, p, 0, 1)
	roster, err := p.Bind(logins(rr, base))
	if err != nil {
		t.Fatal(err)
	}
	results := []workload.Coverage{observed(t, rr[0], 0, false), observed(t, rr[1], 0, false)}
	if err := roster.CheckWindow(0, results); err != nil {
		t.Fatal(err)
	}
	results[0].OK = 0
	if roster.CheckWindow(0, results) == nil {
		t.Fatal("dead G0 reader hidden by other reader")
	}
}

func TestSameWindowWithOneAndTwoDrivers(t *testing.T) {
	t.Parallel()
	const start = 24*time.Hour - 30*time.Second
	for _, c := range []workload.Config{config(workload.G0, 8, 1), config(workload.G1, 32, 1),
		config(workload.H, 4, 2), config(workload.HSpread, 8, 2), config(workload.S, 32, 4), config(workload.SSkew, 32, 2)} {
		p := plan(t, c)
		all := part(t, p, 0, 1)
		single, err := p.Bind(logins(all, base))
		if err != nil {
			t.Fatal(err)
		}
		proof := make([]workload.Coverage, len(all))
		for i, r := range all {
			proof[i] = observed(t, r, start, false)
		}
		if err := single.CheckWindow(start, proof); err != nil {
			t.Fatal(err)
		}
		a, b := part(t, p, 0, 2), part(t, p, 1, 2)
		dual, err := p.Bind(logins(a, math.MaxInt64), logins(b, math.MaxInt64))
		if err != nil {
			t.Fatal(err)
		}
		rows := func(part []workload.Reader) []workload.Coverage {
			out := make([]workload.Coverage, len(part))
			for i, r := range part {
				out[i] = proof[r.LoginAt/(50*time.Millisecond)]
			}
			return out
		}
		if err := dual.CheckWindow(start, rows(a), rows(b)); err != nil {
			t.Fatal(err)
		}
		if dual.CheckWindow(start, proof, proof) == nil {
			t.Fatal("doubled load admitted")
		}
	}
}

func BenchmarkStreamDay(b *testing.B) {
	p, err := workload.New(config(workload.G1, 32, 1))
	if err != nil {
		b.Fatal(err)
	}
	readers, err := p.Part(0, 1)
	if err != nil {
		b.Fatal(err)
	}
	r := readers[0]
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		for start := time.Duration(0); start < 24*time.Hour; start += 30 * time.Second {
			seq, err := r.Events(start)
			if err != nil {
				b.Fatal(err)
			}
			for range seq {
				n++
			}
		}
		if n != 103680 {
			b.Fatal("lost scheduled events")
		}
	}
}
