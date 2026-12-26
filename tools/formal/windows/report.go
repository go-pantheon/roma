// Package windows measures formal load on a monotonic timeline. Feed one plan
// slot per logical operation, including skipped sends. Persist each sealed
// window and any later diagnostics separately. Only logical test IDs belong
// in the coverage ledger, never account IDs or metric labels.
//
// The scheduler owns single-flight enforcement and must not catch up missed
// ticks. Use the independent roster to verify logins and each driver's Users
// against the frozen schedule before accepting a comparison. Pass logical
// Reader.Slot as UID and the workload event's unmodified Due and Group.
// Emit heartbeat and login outcomes separately from business requests.
package windows

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
)

const (
	Width      = 30 * time.Second
	Bucket     = time.Microsecond
	BurstLimit = 2 * time.Millisecond
)

// Identity binds a report to a frozen plan and one driver incarnation.
// Origin is the agreed Unix nanosecond anchor for offset zero, not a source
// of elapsed times. Warmup precedes the first measured window. Use 2m and
// 10 windows per capacity step. Record each driver's measured clock offset
// separately from the agreed anchor.
type Identity struct {
	Plan, Run, Driver string
	Origin            int64
	Warmup            time.Duration
	Windows           int
	Burst             bool
}

type Config struct {
	Identity
	UIDs []int64
}

// Dispatch describes ticks due in one second. MaxLag is the worst actual
// Sent-Due among sends, including refusals, timeouts and stream losses.
type Dispatch struct {
	Sent, MissedBusy, MissedLate    int
	MaxLag                          time.Duration
	MaxOKLag, MaxEnd                time.Duration
	Schedule, OKSchedule, Histogram map[time.Duration]int
}

func (d Dispatch) Planned() int {
	return d.Sent + d.MissedBusy + d.MissedLate
}

// Group embeds meter counters. Histogram (successful End-Due) and Schedule
// (all Sent-Due) use noncumulative frequencies at inclusive upper bounds.
// Max is exact. Seconds partitions the same scheduled ticks by due time.
type Group struct {
	meter.Report
	MaxOKLag                time.Duration
	OKSchedule              map[time.Duration]int
	Schedule                map[time.Duration]int
	Seconds                 []Dispatch
	Busy, Full, Disconnects int
	Mismatch, Duplicate     int
}

// Coverage is per logical user, not per request. Digest covers the ordered
// (due, group) schedule, independent of driver-local event numbering.
type Coverage struct {
	UID                                                       int64 `json:",string"`
	Digest                                                    string
	Planned, OK                                               int
	Business, BusinessOK                                      int
	Path                                                      string
	Refused, WarmBeat, WarmOK, WarmMissedBusy, WarmMissedLate int
}

type Burst struct {
	Due           time.Duration
	Planned, Sent int
	First, Last   time.Duration
}

func (b Burst) Span() time.Duration { return b.Last - b.First }
func (b Burst) Aligned() bool {
	return b.Planned > 0 && b.Sent == b.Planned && b.Span() >= 0 && b.Span() <= BurstLimit
}

// Window is detached at Seal. Start is an offset from Origin. Drops includes
// unexpected disconnects between requests as well as lost calls.
type Window struct {
	Identity
	Index             int
	Start, Resolution time.Duration
	Users             []Coverage
	Groups            []Group
	Bursts            []Burst
	BurstReaders      int
	Drops             int
}

// Passed is the steady-state window gate. A synchronous H observation must
// still be reported separately and cannot qualify for a dual-driver run.
func (w Window) Passed() bool {
	if w.Drops != 0 || len(w.Users) == 0 || len(w.Groups) == 0 {
		return false
	}
	for _, u := range w.Users {
		if u.OK == 0 || u.Business > 0 && u.BusinessOK == 0 {
			return false
		}
	}
	for _, g := range w.Groups {
		if !g.Passed {
			return false
		}
	}
	return !w.Burst || w.Synchronized()
}

// Synchronized requires one complete hot batch each second on this clock.
func (w Window) Synchronized() bool {
	if !w.Burst || len(w.Bursts) != int(Width/time.Second) {
		return false
	}
	first := w.Bursts[0]
	for i, b := range w.Bursts {
		if !b.Aligned() || b.Planned != w.BurstReaders || b.Due != first.Due+time.Duration(i)*time.Second {
			return false
		}
	}
	return true
}

// Groups follow tcp/detail/hot, ws/detail/cold, tcp/detail/spread,
// ws/heartbeat, tcp/login or tcp/<step|flow>/<class>.
func operation(group string) string {
	_, tail, _ := strings.Cut(group, "/")
	op, _, _ := strings.Cut(tail, "/")
	return op
}

func validGroup(group string) bool {
	protocol, rest, ok := strings.Cut(group, "/")
	op, key, classified := strings.Cut(rest, "/")
	if !ok || (protocol != "tcp" && protocol != "ws") || op == "" {
		return false
	}
	switch op {
	case "heartbeat", "login", "logout":
		return !classified
	case "flow", "apply", "approve", "leave", "detail", "create", "close":
		return key == "hot" || key == "cold" || key == "spread"
	default:
		return false
	}
}

func business(group string) bool {
	switch operation(group) {
	case "heartbeat", "login", "logout", "flow":
		return false
	default:
		return true
	}
}

func limit(group string) time.Duration {
	if operation(group) == "flow" {
		return 2 * time.Second
	}
	return time.Second
}

func bucket(d time.Duration) time.Duration {
	return (d + Bucket - 1).Truncate(Bucket)
}

func percentile99(h map[time.Duration]int, n int) time.Duration {
	rank := n - n/100
	for _, upper := range slices.Sorted(maps.Keys(h)) {
		rank -= h[upper]
		if rank <= 0 {
			return upper
		}
	}
	return 0
}

func newGroup(name string, start time.Duration) Group {
	return Group{
		Report:   meter.Report{Start: start, Group: name, Histogram: make(map[time.Duration]int)},
		Schedule: make(map[time.Duration]int), OKSchedule: make(map[time.Duration]int),
		Seconds: make([]Dispatch, Width/time.Second),
	}
}

func (g *Group) finish() {
	g.P99 = percentile99(g.Histogram, g.OK)
	g.Passed = g.Planned > 0 && g.Errors+g.Timeout+g.Rejected == 0 && g.Max <= limit(g.Group)
	if business(g.Group) {
		g.Passed = g.Passed && g.OK >= g.Planned-g.Planned/20 && g.P99 <= 50*time.Millisecond
	} else {
		g.Passed = g.Passed && g.OK == g.Planned
	}
}

func (g *Group) dispatch(due time.Duration, e meter.Event) bool {
	row := &g.Seconds[(due-g.Start)/time.Second]
	switch e.Outcome {
	case "missed_busy":
		row.MissedBusy++
	case "missed_late":
		row.MissedLate++
	default:
		lag := e.Sent - due
		if row.Schedule == nil {
			row.Schedule = map[time.Duration]int{}
		}
		row.Schedule[bucket(lag)]++
		if e.Outcome == "ok" && e.End-due <= limit(g.Group) {
			if row.OKSchedule == nil {
				row.OKSchedule = map[time.Duration]int{}
				row.Histogram = map[time.Duration]int{}
			}
			row.OKSchedule[bucket(lag)]++
			row.Histogram[bucket(e.End-due)]++
			row.MaxOKLag = max(row.MaxOKLag, lag)
			row.MaxEnd = max(row.MaxEnd, e.End-due)
			g.OKSchedule[bucket(lag)]++
			g.MaxOKLag = max(g.MaxOKLag, lag)
		}
		row.Sent++
		row.MaxLag = max(row.MaxLag, lag)
		g.Schedule[bucket(lag)]++
		return true
	}
	return false
}

func (g *Group) add(r meter.Report) {
	g.Planned += r.Planned
	g.OK += r.OK
	g.MissedBusy += r.MissedBusy
	g.MissedLate += r.MissedLate
	g.Rejected += r.Rejected
	g.Timeout += r.Timeout
	g.Errors += r.Errors
	g.Late += r.Late
	g.Max = max(g.Max, r.Max)
	for d, n := range r.Histogram {
		g.Histogram[bucket(d)] += n
	}
}

// Keep work for meter.Evaluate bounded even at long, high-rate plateaus.
// Original identities and timings are checked before local renumbering.
const batchSize = 512

type batch struct {
	slots  []meter.Slot
	events []meter.Event
}

func (b *batch) flush(f *frame) error {
	if len(b.events) == 0 {
		return nil
	}
	reports, err := meter.Evaluate(b.slots, b.events, Width)
	if err != nil {
		return err
	}
	for _, r := range reports {
		f.groups[r.Group].add(r)
	}
	b.slots = b.slots[:0]
	b.events = b.events[:0]
	return nil
}

func (b *batch) add(f *frame, slot meter.Slot, e meter.Event) error {
	id := int64(len(b.slots) + 1)
	slot.ID = id
	e.ID = id
	b.slots = append(b.slots, slot)
	b.events = append(b.events, e)
	if len(b.events) == batchSize {
		return b.flush(f)
	}
	return nil
}

// MarshalJSON preserves the meter API while distinguishing a genuine zero from no sample.
func (g Group) MarshalJSON() ([]byte, error) {
	type raw Group
	var p *time.Duration
	if g.OK > 0 {
		p = &g.P99
	}
	return json.Marshal(struct {
		raw
		P99 *time.Duration
	}{raw(g), p})
}
