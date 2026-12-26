package windows

import (
	"cmp"
	"encoding/hex"
	"maps"
	"math"
	"slices"
	"time"
)

// Sample carries a sealed window and the highest fraction of any resource
// budget used by this driver in that window. Leave Peak nil for incomplete
// telemetry. The caller verifies the frozen budgets and the physical roster.
type Sample struct {
	Window
	Peak *float64
}

type Metrics struct {
	OK  int
	RPS float64
	P99 time.Duration
}

// Valid checks the driver control. Passed also requires steady-state gates.
// At Close, a failed window cannot be hidden by the full-run distribution.
type Verdict struct {
	Single, Dual                         Metrics
	ThroughputOK, LatencyOK, ResourcesOK bool
	Valid, Passed                        bool
}

// Comparison consumes aligned triples in order. It retains only the roster,
// cumulative success buckets and gates. Call from one reducer goroutine.
type Comparison struct {
	single, left, right Config
	base, pair          distribution
	next                int
	gates               Verdict
	closed              bool
}

func sortedIDs(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// NewComparison freezes three individual rosters before consuming evidence.
// The separate baseline may have a different epoch. Both shards must agree
// on the same epoch and partition the exact logical roster evenly.
func NewComparison(single, left, right Config) (*Comparison, error) {
	if !single.valid() || !left.valid() || !right.valid() || single.Burst || left.Burst || right.Burst ||
		single.Plan != left.Plan || single.Plan != right.Plan || single.Windows != left.Windows || single.Windows != right.Windows ||
		single.Warmup != left.Warmup || single.Warmup != right.Warmup || single.Run == left.Run ||
		left.Run != right.Run || left.Driver == right.Driver || left.Origin != right.Origin ||
		len(left.UIDs) > len(right.UIDs)+1 || len(right.UIDs) > len(left.UIDs)+1 {
		return nil, ErrEvidence
	}
	single.UIDs = sortedIDs(single.UIDs)
	left.UIDs = sortedIDs(left.UIDs)
	right.UIDs = sortedIDs(right.UIDs)
	union := slices.Concat(left.UIDs, right.UIDs)
	slices.Sort(union)
	if !slices.Equal(single.UIDs, union) {
		return nil, ErrEvidence
	}
	return &Comparison{single: single, left: left, right: right,
		gates: Verdict{ThroughputOK: true, LatencyOK: true, ResourcesOK: true, Valid: true, Passed: true}}, nil
}

// Add returns the merged window with no individual Driver ID. Discard the
// comparison on evidence errors. Performance failures still yield reports.
func (c *Comparison) Add(single, left, right Sample) (Window, Verdict, error) {
	if c.closed || c.next >= c.single.Windows ||
		!single.matches(c.single, c.next) || !left.matches(c.left, c.next) || !right.matches(c.right, c.next) {
		c.closed = true
		return Window{}, Verdict{}, ErrEvidence
	}
	merged := merge(left.Window, right.Window)
	if c.single.Windows >= 10 && c.single.Warmup == 2*time.Minute && (!single.ValidVisitors() || !left.ValidVisitors() || !right.ValidVisitors() || !single.WarmPassed() || !merged.WarmPassed()) {
		c.closed = true
		return Window{}, Verdict{}, ErrEvidence
	}
	if !samePlan(single.Window, merged) {
		c.closed = true
		return Window{}, Verdict{}, ErrEvidence
	}
	a, b := successes(single.Window), successes(merged)
	c.base.add(a)
	c.pair.add(b)
	c.next++
	gates := Verdict{ThroughputOK: true, LatencyOK: true, ResourcesOK: max(*single.Peak, *left.Peak, *right.Peak) <= 0.70,
		Valid: single.Drops == 0 && merged.Drops == 0, Passed: single.Passed() && merged.Passed()}
	v := gates.check(a, b, 1)
	c.gates.ThroughputOK = c.gates.ThroughputOK && v.ThroughputOK
	c.gates.LatencyOK = c.gates.LatencyOK && v.LatencyOK
	c.gates.ResourcesOK = c.gates.ResourcesOK && v.ResourcesOK
	c.gates.Valid = c.gates.Valid && v.Valid
	c.gates.Passed = c.gates.Passed && v.Passed
	return merged, v, nil
}

func (c *Comparison) Close() (Verdict, error) {
	if c.closed || c.next == 0 || c.next != c.single.Windows {
		c.closed = true
		return Verdict{}, ErrEvidence
	}
	c.closed = true
	return c.gates.check(c.base, c.pair, c.next), nil
}

func merge(a, b Window) Window {
	w := Window{Identity: a.Identity, Index: a.Index, Start: a.Start, Resolution: Bucket,
		Users: slices.Concat(a.Users, b.Users), Drops: a.Drops + b.Drops}
	w.Driver = ""
	slices.SortFunc(w.Users, func(x, y Coverage) int { return cmp.Compare(x.UID, y.UID) })
	groups := make(map[string]*Group)
	for _, src := range []Window{a, b} {
		for _, r := range src.Groups {
			g := groups[r.Group]
			if g == nil {
				fresh := newGroup(r.Group, w.Start)
				g = &fresh
				groups[r.Group] = g
			}
			g.add(r.Report)
			g.Busy += r.Busy
			g.Full += r.Full
			g.Disconnects += r.Disconnects
			g.Mismatch += r.Mismatch
			g.Duplicate += r.Duplicate
			for i, x := range r.Seconds {
				dst := &g.Seconds[i]
				dst.Sent += x.Sent
				dst.MissedBusy += x.MissedBusy
				dst.MissedLate += x.MissedLate
				dst.MaxLag = max(dst.MaxLag, x.MaxLag)
				dst.MaxOKLag = max(dst.MaxOKLag, x.MaxOKLag)
				dst.MaxEnd = max(dst.MaxEnd, x.MaxEnd)
				dst.Schedule = sumHist(dst.Schedule, x.Schedule)
				dst.OKSchedule = sumHist(dst.OKSchedule, x.OKSchedule)
				dst.Histogram = sumHist(dst.Histogram, x.Histogram)
			}
			g.MaxOKLag = max(g.MaxOKLag, r.MaxOKLag)
			g.OKSchedule = sumHist(g.OKSchedule, r.OKSchedule)
			for d, n := range r.Schedule {
				g.Schedule[d] += n
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		g := groups[name]
		g.finish()
		w.Groups = append(w.Groups, *g)
	}
	return w
}

func samePlan(a, b Window) bool {
	if len(a.Groups) != len(b.Groups) || len(a.Users) != len(b.Users) {
		return false
	}
	for i, g := range a.Groups {
		other := b.Groups[i]
		if g.Group != other.Group || g.Planned != other.Planned {
			return false
		}
		for second, ticks := range g.Seconds {
			if ticks.Planned() != other.Seconds[second].Planned() {
				return false
			}
		}
	}
	for i, u := range a.Users {
		other := b.Users[i]
		if u.UID != other.UID || u.Digest != other.Digest || u.Planned != other.Planned || u.Path != other.Path || u.Business != other.Business {
			return false
		}
	}
	return true
}

type distribution struct {
	n    int
	hist map[time.Duration]int
}

// Exclude login, flow summaries and heartbeats from business throughput.
// A G0 control compares only heartbeats.
func successes(w Window) distribution {
	hasBusiness := slices.ContainsFunc(w.Groups, func(g Group) bool { return business(g.Group) })
	var d distribution
	for _, g := range w.Groups {
		if business(g.Group) || !hasBusiness && operation(g.Group) == "heartbeat" {
			d.add(distribution{g.OK, g.Histogram})
		}
	}
	return d
}

func (d *distribution) add(x distribution) {
	if d.hist == nil {
		d.hist = make(map[time.Duration]int)
	}
	d.n += x.n
	for k, n := range x.hist {
		d.hist[k] += n
	}
}

func (d distribution) metrics(windows int) Metrics {
	return Metrics{OK: d.n, RPS: float64(d.n) / (float64(windows) * Width.Seconds()), P99: percentile99(d.hist, d.n)}
}

// Durations are equal, so compare integer counts without floating-point
// rounding. A zero baseline has no defined relative change.
func within(base, actual int64) bool {
	return base > 0 && max(base, actual)-min(base, actual) <= base/10
}

func (v Verdict) check(a, b distribution, windows int) Verdict {
	v.Single, v.Dual = a.metrics(windows), b.metrics(windows)
	v.ThroughputOK = v.ThroughputOK && within(int64(a.n), int64(b.n))
	v.LatencyOK = v.LatencyOK && within(int64(v.Single.P99), int64(v.Dual.P99))
	v.Valid = v.Valid && v.ThroughputOK && v.LatencyOK && v.ResourcesOK
	v.Passed = v.Passed && v.Valid
	return v
}

// Validate persisted evidence before adding any counters. Check coverage
// against both the predeclared partition and the independent group totals.
func (u Coverage) consistent() bool {
	if len(u.Digest) != 64 || u.Planned <= 0 || u.OK < 0 || u.OK > u.Planned ||
		u.Business < 0 || u.Business > u.Planned || u.BusinessOK < 0 ||
		u.BusinessOK > min(u.OK, u.Business) || u.OK-u.BusinessOK > u.Planned-u.Business {
		return false
	}
	_, err := hex.DecodeString(u.Digest)
	return err == nil
}

func (s Sample) matches(c Config, index int) bool {
	if s.Identity != c.Identity || s.Index != index || s.Start != c.Warmup+time.Duration(index)*Width ||
		s.Resolution != Bucket || len(s.Users) != len(c.UIDs) || s.BurstReaders != 0 || len(s.Bursts) != 0 || len(s.Groups) == 0 ||
		s.Peak == nil || !(*s.Peak >= 0 && *s.Peak <= math.MaxFloat64) || s.Drops < 0 || s.Drops > len(s.Users) {
		return false
	}
	var planned, ok, work, done int
	for i, u := range s.Users {
		if u.UID != c.UIDs[i] || !u.consistent() || u.Planned > math.MaxInt32-planned {
			return false
		}
		planned += u.Planned
		ok += u.OK
		work += u.Business
		done += u.BusinessOK
	}
	prev := ""
	losses := 0
	for _, g := range s.Groups {
		if g.Group <= prev || g.Start != s.Start || g.Planned > planned || !g.consistent() {
			return false
		}
		prev = g.Group
		planned -= g.Planned
		ok -= g.OK
		losses += g.Disconnects
		if business(g.Group) {
			work -= g.Planned
			done -= g.OK
		}
	}
	return planned == 0 && ok == 0 && work == 0 && done == 0 && losses <= s.Drops
}

func (g Group) consistent() bool {
	if !validGroup(g.Group) || g.Planned <= 0 || g.Max < 0 || g.Max > limit(g.Group) ||
		g.Late < 0 || g.Late > g.Timeout || !withinCount(g.Errors, g.Disconnects, g.Mismatch, g.Duplicate) ||
		!withinCount(g.Rejected, g.Busy, g.Full) {
		return false
	}
	remaining := g.Planned
	for _, n := range []int{g.OK, g.Timeout, g.Rejected, g.Errors, g.MissedBusy, g.MissedLate} {
		if n < 0 || n > remaining {
			return false
		}
		remaining -= n
	}
	if remaining != 0 || !g.causal() || !validBuckets(g.Histogram, g.OK, bucket(g.Max)) ||
		!g.validSchedule() ||
		g.OK == 0 && g.Max != 0 || g.OK > 0 && g.Histogram[bucket(g.Max)] == 0 {
		return false
	}
	p99, passed := g.P99, g.Passed
	g.finish()
	return g.P99 == p99 && g.Passed == passed
}

func withinCount(total int, parts ...int) bool {
	for _, part := range parts {
		if part < 0 || part > total {
			return false
		}
		total -= part
	}
	return true
}

func (g Group) validSchedule() bool {
	if len(g.Seconds) != int(Width/time.Second) {
		return false
	}
	sent := g.Planned - g.MissedBusy - g.MissedLate
	remaining, busy, late := sent, g.MissedBusy, g.MissedLate
	var lag time.Duration
	for _, r := range g.Seconds {
		if r.Sent < 0 || r.Sent > remaining || r.MissedBusy < 0 || r.MissedBusy > busy || r.MissedLate < 0 || r.MissedLate > late ||
			r.MaxLag < 0 || r.MaxLag >= limit(g.Group) || r.Sent == 0 && r.MaxLag != 0 {
			return false
		}
		remaining -= r.Sent
		busy -= r.MissedBusy
		late -= r.MissedLate
		lag = max(lag, r.MaxLag)
	}
	return remaining == 0 && busy == 0 && late == 0 && validBuckets(g.Schedule, sent, bucket(lag)) &&
		(sent == 0 || g.Schedule[bucket(lag)] > 0)
}

func validBuckets(hist map[time.Duration]int, count int, upper time.Duration) bool {
	for d, n := range hist {
		if d < 0 || d > upper || d%Bucket != 0 || n <= 0 || n > count {
			return false
		}
		count -= n
	}
	return count == 0
}

func sumHist(dst, src map[time.Duration]int) map[time.Duration]int {
	if dst == nil && len(src) > 0 {
		dst = map[time.Duration]int{}
	}
	for k, v := range src {
		dst[k] += v
	}
	return dst
}

// Compare like populations. A slow refusal contributes only to all sends.
func (g Group) causal() bool {
	var all, ok, end map[time.Duration]int
	var maxLag, maxEnd time.Duration
	for _, s := range g.Seconds {
		if s.Sent < 0 || s.Sent > g.Planned || s.MaxOKLag < 0 || s.MaxOKLag > s.MaxLag || s.MaxOKLag > s.MaxEnd || s.MaxEnd > limit(g.Group) || !validBuckets(s.Schedule, s.Sent, bucket(s.MaxLag)) || s.Sent > 0 && s.Schedule[bucket(s.MaxLag)] == 0 {
			return false
		}
		last := bucket(s.MaxLag)
		if s.MaxOKLag < s.MaxLag && s.Schedule[last] == s.OKSchedule[last] {
			return false
		}
		n := 0
		for d, v := range s.OKSchedule {
			if v <= 0 || v > s.Schedule[d] {
				return false
			}
			n += v
		}
		if !validBuckets(s.OKSchedule, n, bucket(s.MaxOKLag)) || !validBuckets(s.Histogram, n, bucket(s.MaxEnd)) ||
			n == 0 && s.MaxEnd != 0 || n > 0 && (s.OKSchedule[bucket(s.MaxOKLag)] == 0 || s.Histogram[bucket(s.MaxEnd)] == 0) {
			return false
		}
		balance := 0
		for _, d := range slices.Sorted(maps.Keys(sumHist(maps.Clone(s.Schedule), s.Histogram))) {
			balance += s.OKSchedule[d] - s.Histogram[d]
			if balance < 0 {
				return false
			}
		}
		all = sumHist(all, s.Schedule)
		ok = sumHist(ok, s.OKSchedule)
		end = sumHist(end, s.Histogram)
		maxLag = max(maxLag, s.MaxOKLag)
		maxEnd = max(maxEnd, s.MaxEnd)
	}
	return g.MaxOKLag == maxLag && g.Max == maxEnd && maps.Equal(all, g.Schedule) && maps.Equal(ok, g.OKSchedule) && maps.Equal(end, g.Histogram)
}

// Valid reports whether the raw counts, quantile and time bounds agree.
func (g Group) Valid() bool { return g.consistent() }

// Combined applies group gates once, after merging raw frequencies.
func Combined(w Window, peer *Window) Window {
	if peer == nil {
		return w
	}
	return merge(w, *peer)
}
