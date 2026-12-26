package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/capacity/wire"
	"github.com/stretchr/testify/require"
)

func TestSchedule(t *testing.T) {
	t.Parallel()
	for _, burst := range []bool{false, true} {
		a := schedule(0, 4, 1, 25, burst)
		b := schedule(3, 4, 1, 25, burst)
		require.Len(t, a, 25)
		require.Equal(t, int64(100), b[24].ID)
		require.Zero(t, a[0].Due)
		require.Equal(t, "ws/detail/hot", b[0].Group)
		want := 30 * time.Millisecond
		if burst {
			want = 0
		}
		require.Equal(t, want, b[0].Due)
		require.Equal(t, 960*time.Millisecond+want, b[24].Due)
	}
}

func TestNoCatchup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		slots := schedule(0, 1, 1, 25, true)
		start := time.Now()
		var sends []time.Duration
		events := drive(start, slots, 40*time.Millisecond, func(deadline time.Time) error {
			sends = append(sends, time.Since(start))
			if len(sends) == 1 {
				require.Equal(t, start.Add(time.Second), deadline)
				time.Sleep(90 * time.Millisecond)
			}
			return nil
		})
		require.Len(t, sends, 23)
		require.Equal(t, 120*time.Millisecond, sends[1])
		require.Equal(t, "missed_busy", events[1].Outcome)
		require.Equal(t, "missed_busy", events[2].Outcome)
		reports, err := meter.Evaluate(slots, events, time.Second)
		require.NoError(t, err)
		require.False(t, reports[0].Passed)
	})
}

func TestBrokenStream(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		events := drive(time.Now(), schedule(0, 2, 1, 4, true), 250*time.Millisecond, func(time.Time) error {
			calls++
			return errors.New("closed")
		})
		require.Len(t, events, 1)
		require.Equal(t, "error", events[0].Outcome)
		require.Equal(t, 1, calls)
	})
}

func TestTargets(t *testing.T) {
	t.Parallel()
	opts := options{seconds: 15, hz: 1, window: 5}
	f := fixture{Tokens: make([]string, 32), Created: 1}
	require.True(t, f.valid(opts, "memory", "", ""))
	require.False(t, f.valid(opts, "real", "spread", "32"))
	f.Profile = "spread"
	for k := range 16 {
		f.Times = append(f.Times, int64(200+k))
	}
	require.True(t, f.valid(opts, "real", "spread", "32"))
	require.False(t, f.valid(opts, "real", "spread", "30"))
	for i := range f.Tokens {
		room, created := f.target(i)
		require.Equal(t, int64(72+2*(i%16)), room)
		require.Equal(t, int64(200+i%16), created)
		slots := f.plan(i, opts)
		require.Len(t, slots, 15)
		require.Equal(t, []string{"tcp/detail/spread", "ws/detail/spread"}[i%2], slots[0].Group)
	}
	f.Times[15] = 0
	require.False(t, f.valid(opts, "real", "spread", "32"))
}

func TestHotPlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ n, hz, seconds, total int }{{32, 25, 12, 45}, {12, 23, 35, 50}} {
		opts := options{seconds: tc.seconds, hz: tc.hz, window: 5}
		f := fixture{Profile: "hot", Tokens: make([]string, tc.n+2), Times: []int64{11, 22}}
		require.True(t, f.valid(opts, "real", "hot", fmt.Sprint(tc.n)))
		require.False(t, f.valid(opts, "real", "hot", fmt.Sprint(tc.n+2)))
		require.Equal(t, tc.total, f.duration(opts))
		mainCount := tc.n * (tc.seconds*tc.hz + tc.total - tc.seconds)
		var plan []meter.Slot
		var events []meter.Event
		for i := range f.Tokens {
			slots := f.plan(i, opts)
			room, created := f.target(i)
			proto := []string{"tcp/detail/", "ws/detail/"}[i%2]
			if i >= tc.n {
				require.Equal(t, int64(74), room)
				require.Equal(t, int64(22), created)
				require.Len(t, slots, 5*tc.total)
				require.Equal(t, proto+"cold", slots[0].Group)
				require.Equal(t, 200*time.Millisecond, slots[1].Due-slots[0].Due)
			} else {
				require.Equal(t, int64(72), room)
				require.Equal(t, int64(11), created)
				require.Len(t, slots, mainCount/tc.n)
				first := tc.seconds * tc.hz
				require.Equal(t, proto+"hot", slots[first-1].Group)
				require.Equal(t, proto+"transition", slots[first].Group)
				require.Equal(t, tc.seconds, int(slots[first].Due/time.Second))
				require.Equal(t, proto+"recovery", slots[len(slots)-10].Group)
				require.Equal(t, tc.total-10, int(slots[len(slots)-10].Due/time.Second))
			}
			plan = append(plan, slots...)
			for _, s := range slots {
				id := int(s.ID) - 1
				visitor := id % tc.n
				if id >= mainCount {
					visitor = tc.n + (id-mainCount)%2
				}
				require.Equal(t, i, visitor)
				events = append(events, meter.Event{ID: s.ID, Sent: s.Due, End: s.Due, Outcome: "ok"})
			}
		}
		r, err := evaluate(plan, events, 5, true)
		require.NoError(t, err)
		require.True(t, r.Passed)
		require.Len(t, r.Plan, mainCount+10*tc.total)
		events[mainCount] = meter.Event{ID: int64(mainCount + 1), Outcome: "missed_busy"}
		r, err = evaluate(plan, events, 5, true)
		require.NoError(t, err)
		require.False(t, r.Passed)
	}
}

func TestRejectionAndTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		slots := schedule(0, 1, 1, 3, false)
		calls := 0
		events := drive(time.Now(), slots, time.Second/3, func(time.Time) error {
			calls++
			if calls == 1 {
				return fmt.Errorf("detail: %w", wire.ErrWindowFull)
			}
			return nil
		})
		require.Equal(t, 3, calls)
		require.Equal(t, "rejected", events[0].Outcome)
		require.Equal(t, "ok", events[1].Outcome)
		r, err := evaluate(slots, events, 5, true)
		require.NoError(t, err)
		require.False(t, r.Passed)
		require.Equal(t, 1, r.Reports[0].Rejected)
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"plan":[{"ID":1,"Group":"tcp/detail/hot","Due":0}`)
		require.Contains(t, string(raw), `"passed":false`)
		memory, err := evaluate(slots, events, 5, false)
		require.NoError(t, err)
		raw, err = json.Marshal(memory)
		require.NoError(t, err)
		require.NotContains(t, string(raw), `"plan"`)
		unknown := drive(time.Now(), slots, time.Second/3, func(time.Time) error { return errors.New("room_command_window_full") })
		require.Len(t, unknown, 1)
		require.Equal(t, "error", unknown[0].Outcome)
		events = drive(time.Now(), slots, time.Second/3, func(time.Time) error {
			time.Sleep(time.Second)
			return errors.New("deadline")
		})
		require.Len(t, events, 1)
		require.Equal(t, "timeout", events[0].Outcome)
		r, err = evaluate(slots, events, 5, true)
		require.Error(t, err)
		require.False(t, r.Passed)
		require.Equal(t, slots, r.Plan)
		require.Equal(t, events, r.Events)
	})
}
