package windows_test

import (
	"fmt"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/formal/windows"
)

func checked[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// Two G0 readers, one measured window after four warmup windows. These
// illustrative inputs use the driver's real logical slots, groups and units.
// A live driver calls Begin at the scheduled tick and Record after validating
// the reply. The six planned ticks per reader come from the frozen workload.
func ExampleComparison() {
	one := windows.Config{
		Identity: windows.Identity{Plan: "G0-mixed-7", Run: "reference", Driver: "load-0",
			Origin: 1_800_000_000_000_000_000, Warmup: 2 * time.Minute, Windows: 1},
		UIDs: []int64{1, 2},
	}
	a, b := one, one
	a.Run, b.Run = "control", "control"
	a.Origin += int64(time.Hour)
	b.Origin = a.Origin
	b.Driver = "load-1"
	a.UIDs, b.UIDs = []int64{1}, []int64{2}
	comparison := checked(windows.NewComparison(one, a, b))

	// Monotonic offsets in milliseconds. UID means logical reader Slot.
	type observation struct{ uid, id, due, sent, end int64 }
	rows := []observation{
		{1, 1, 120125, 120126, 120129}, {2, 1, 120530, 120530, 120534},
		{1, 2, 125125, 125125, 125128}, {2, 2, 125530, 125531, 125533},
		{1, 3, 130125, 130126, 130129}, {2, 3, 130530, 130530, 130533},
		{1, 4, 135125, 135125, 135129}, {2, 4, 135530, 135530, 135534},
		{1, 5, 140125, 140126, 140129}, {2, 5, 140530, 140531, 140534},
		{1, 6, 145125, 145125, 145128}, {2, 6, 145530, 145530, 145534},
	}
	reduce := func(c windows.Config, peak float64) windows.Sample {
		stream := checked(windows.New(c))
		for _, r := range rows {
			if len(c.UIDs) == 1 && c.UIDs[0] != r.uid {
				continue
			}
			group := "tcp/heartbeat"
			if r.uid == 2 {
				group = "ws/heartbeat"
			}
			ticket := checked(stream.Begin(r.uid, meter.Slot{ID: r.id, Group: group, Due: time.Duration(r.due) * time.Millisecond}))
			if err := ticket.Record(meter.Event{ID: r.id, Sent: time.Duration(r.sent) * time.Millisecond,
				End: time.Duration(r.end) * time.Millisecond, Outcome: "ok"}); err != nil {
				panic(err)
			}
		}
		w := checked(stream.Seal(0, 6*len(c.UIDs)))
		if err := stream.Close(); err != nil {
			panic(err)
		}
		return windows.Sample{Window: w, Peak: &peak}
	}
	w, _, err := comparison.Add(reduce(one, 0.55), reduce(a, 0.32), reduce(b, 0.34))
	if err != nil {
		panic(err)
	}
	result := checked(comparison.Close())
	fmt.Println(w.Start, len(w.Users), w.Groups[0].OK, w.Groups[1].OK)
	fmt.Println(result.Dual.RPS, result.Dual.P99, result.Valid, result.Passed)
	// Output:
	// 2m0s 2 6 6
	// 0.4 4ms true true
}
