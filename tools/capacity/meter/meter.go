// Package meter evaluates one terminal event per planned business request.
// All times are nanoseconds relative to the same monotonic origin.
package meter

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Slot struct {
	ID    int64
	Group string
	Due   time.Duration
}

type Event struct {
	ID        int64
	Sent, End time.Duration
	Outcome   string
}

type Report struct {
	Group                     string
	Start                     time.Duration
	Planned, OK               int
	Rejected, Errors, Timeout int
	MissedBusy, MissedLate    int
	Late                      int                   // Subset of Timeout with a response after the deadline.
	Histogram                 map[time.Duration]int // Successful End-Due frequencies. Merge by adding counts per key.
	P99, Max                  time.Duration
	Passed                    bool
}

// Evaluate returns nonempty windows ordered by start then group. IDs must
// cover 1..len(plan) exactly once in each input, in any order.
func Evaluate(plan []Slot, events []Event, window time.Duration) ([]Report, error) {
	if window <= 0 || len(plan) == 0 || len(plan) != len(events) {
		return nil, fmt.Errorf("invalid window %v or counts: %d slots, %d events", window, len(plan), len(events))
	}
	byID := make([]*Event, len(plan))
	for i, e := range events {
		if e.ID < 1 || e.ID > int64(len(plan)) || byID[e.ID-1] != nil {
			return nil, fmt.Errorf("unknown or duplicate event ID %d", e.ID)
		}
		byID[e.ID-1] = &events[i]
	}
	type key struct {
		start time.Duration
		group string
	}
	groups := make(map[key]*Report)
	for _, s := range plan {
		if s.ID < 1 || s.ID > int64(len(plan)) || byID[s.ID-1] == nil ||
			s.Due < 0 || strings.TrimSpace(s.Group) == "" || !utf8.ValidString(s.Group) {
			return nil, fmt.Errorf("invalid or duplicate slot %d", s.ID)
		}
		k := key{s.Due - s.Due%window, s.Group}
		r := groups[k]
		if r == nil {
			r = &Report{Group: k.group, Start: k.start, Histogram: make(map[time.Duration]int)}
			groups[k] = r
		}
		if err := r.record(s.Due, *byID[s.ID-1]); err != nil {
			return nil, err
		}
		byID[s.ID-1] = nil
	}
	reports := make([]Report, 0, len(groups))
	for _, r := range groups {
		r.finish()
		reports = append(reports, *r)
	}
	slices.SortFunc(reports, func(a, b Report) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.Group, b.Group))
	})
	return reports, nil
}

func (r *Report) record(due time.Duration, e Event) error {
	r.Planned++
	elapsed := e.End - due
	switch e.Outcome {
	case "missed_busy", "missed_late":
		if e.Sent != 0 || e.End < due {
			return fmt.Errorf("invalid missed event %d", e.ID)
		}
		if e.Outcome == "missed_busy" {
			r.MissedBusy++
		} else {
			r.MissedLate++
		}
		return nil
	case "ok", "rejected", "error", "timeout":
		if e.Sent < due || e.End < e.Sent || e.Sent-due >= time.Second {
			return fmt.Errorf("invalid send or end time for event %d", e.ID)
		}
	default:
		return fmt.Errorf("unknown outcome %q for event %d", e.Outcome, e.ID)
	}
	switch {
	case e.Outcome == "timeout":
		if elapsed < time.Second {
			return fmt.Errorf("premature timeout for event %d", e.ID)
		}
		r.Timeout++
	case elapsed > time.Second:
		r.Timeout++
		r.Late++
	case e.Outcome == "rejected":
		r.Rejected++
	case e.Outcome == "error":
		r.Errors++
	default:
		r.OK++
		r.Histogram[elapsed]++
		r.Max = max(r.Max, elapsed)
	}
	return nil
}

func (r *Report) finish() {
	rank := r.OK - r.OK/100 // ceil(0.99 * OK)
	for _, d := range slices.Sorted(maps.Keys(r.Histogram)) {
		rank -= r.Histogram[d]
		if rank <= 0 {
			r.P99 = d
			break
		}
	}
	r.Passed = r.OK >= r.Planned-r.Planned/20 && r.Rejected+r.Errors+r.Timeout == 0 &&
		r.P99 <= 50*time.Millisecond && r.Max <= time.Second
}
