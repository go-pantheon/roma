package meter

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func sample(n int) ([]Slot, []Event) {
	plan, events := make([]Slot, n), make([]Event, n)
	for i := range n {
		id := int64(i + 1)
		plan[i] = Slot{id, "tcp/read/hot", 0}
		events[i] = Event{id, 40 * time.Millisecond, 50 * time.Millisecond, "ok"}
	}
	return plan, events
}

func evaluate(t *testing.T, plan []Slot, events []Event) []Report {
	t.Helper()
	reports, err := Evaluate(plan, events, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = json.Marshal(reports); err != nil {
		t.Fatal(err)
	}
	return reports
}

func TestThresholds(t *testing.T) {
	t.Parallel()
	plan, events := sample(100)
	for i := range 5 {
		events[i] = Event{int64(i + 1), 0, 1, "missed_busy"}
	}
	r := evaluate(t, plan, events)[0]
	if !r.Passed || r.Planned != 100 || r.OK != 95 || r.MissedBusy != 5 {
		t.Fatal(r)
	}
	events[5] = Event{6, 0, 1, "missed_late"}
	if r = evaluate(t, plan, events)[0]; r.Passed || r.OK != 94 || r.MissedLate != 1 {
		t.Fatal(r)
	}

	plan, events = sample(100)
	events[0].End = time.Second
	if r = evaluate(t, plan, events)[0]; !r.Passed || r.Max != time.Second || r.P99 != 50*time.Millisecond {
		t.Fatal(r)
	}
	events[1].End++
	if r = evaluate(t, plan, events)[0]; r.Passed || r.P99 != 50*time.Millisecond+1 {
		t.Fatal(r)
	}
	events[1].End--
	events[0].End++
	if r = evaluate(t, plan, events)[0]; r.Passed || r.Timeout != 1 || r.Late != 1 || r.OK != 99 || r.Max != 50*time.Millisecond {
		t.Fatal(r)
	}
	events[0].Outcome = "timeout"
	if r = evaluate(t, plan, events)[0]; r.Passed || r.Timeout != 1 || r.Late != 0 {
		t.Fatal(r)
	}
	events[0].End = time.Millisecond * 41
	events[0].Outcome = "error"
	if r = evaluate(t, plan, events)[0]; r.Passed || r.Errors != 1 || r.Rejected != 0 {
		t.Fatal(r)
	}
	events[0].Outcome = "rejected"
	if r = evaluate(t, plan, events)[0]; r.Passed || r.Rejected != 1 || r.Errors != 0 {
		t.Fatal(r)
	}
}

func TestPlanWindows(t *testing.T) {
	t.Parallel()
	plan := []Slot{{1, "hot", time.Second - 1}, {2, "cold", time.Second}, {3, "hot", time.Second}}
	events := []Event{{3, time.Second, time.Second, "ok"}, {1, time.Second, time.Second + 1, "ok"}, {2, time.Second, time.Second, "error"}}
	reports := evaluate(t, plan, events)
	if len(reports) != 3 || reports[0].Start != 0 || reports[0].Histogram[2] != 1 || !reports[0].Passed ||
		reports[1].Start != time.Second || reports[1].Group != "cold" || reports[1].Passed || !reports[2].Passed {
		t.Fatal(reports)
	}
	if _, err := Evaluate(plan, events[1:2], time.Second); err == nil {
		t.Fatal("missing entire window")
	}
}

func TestInvalidEvidence(t *testing.T) {
	t.Parallel()
	plan, events := sample(100)
	invalid := func(name string, p []Slot, e []Event, w time.Duration) {
		t.Helper()
		if reports, err := Evaluate(p, e, w); err == nil || len(reports) != 0 {
			t.Errorf("accepted %s", name)
		}
	}
	invalid("duplicate reply", plan, append(slices.Clone(events), events[0]), time.Second)
	invalid("zero window", plan, events, 0)
	invalid("empty plan", nil, nil, time.Second)
	events[0] = events[1]
	invalid("duplicate hiding loss", plan, events, time.Second)
	plan[0] = plan[1]
	invalid("duplicate plan", plan, events, time.Second)
	for _, e := range []Event{
		{2, 1, 2, "ok"}, {1, 0, 2, "ok"}, {1, 2, 1, "ok"}, {1, 1, 2, "unknown"},
		{1, 1, 2, "missed_busy"}, {1, 0, 0, "missed_late"}, {1, 1, time.Second, "timeout"},
	} {
		invalid(e.Outcome, []Slot{{1, "cold", 1}}, []Event{e}, time.Second)
	}
}

func TestPartialWindowRanks(t *testing.T) {
	t.Parallel()
	plan, events := sample(99)
	events[98].End++
	if r := evaluate(t, plan, events)[0]; r.Passed || r.P99 != events[98].End || r.Histogram[50*time.Millisecond] != 98 || r.Histogram[events[98].End] != 1 {
		t.Fatal(r)
	}
	events[98].End--
	for i := range 4 {
		events[i] = Event{int64(i + 1), 0, 1, "missed_busy"}
	}
	if r := evaluate(t, plan, events)[0]; !r.Passed {
		t.Fatal(r)
	}
	events[4] = Event{5, 0, 1, "missed_busy"}
	if r := evaluate(t, plan, events)[0]; r.Passed {
		t.Fatal(r)
	}
}
