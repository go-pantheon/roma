package windows

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/stretchr/testify/require"
)

const ms = time.Millisecond
const hot = "tcp/detail/hot"

func config(ids ...int64) Config {
	return Config{Identity: Identity{Plan: "G1-seed-7", Run: "single", Driver: "load-0", Origin: 1_800_000_000_000_000_000, Warmup: 2 * time.Minute, Windows: 1}, UIDs: ids}
}

func open(t *testing.T, c Config) *Stream {
	t.Helper()
	s, err := New(c)
	require.NoError(t, err)
	return s
}

func begin(t *testing.T, s *Stream, uid, id int64, group string, due time.Duration) *Ticket {
	t.Helper()
	v, err := s.Begin(uid, meter.Slot{ID: id, Group: group, Due: due})
	require.NoError(t, err)
	return v
}

func seal(t *testing.T, s *Stream, index, n int) Window {
	t.Helper()
	w, err := s.Seal(index, n)
	require.NoError(t, err)
	return w
}

func TestDueOwnsWindowEvenAfterTimeout(t *testing.T) {
	t.Parallel()
	c := config(101)
	c.Windows = 2
	s := open(t, c)
	start := c.Warmup
	boundary := start + Width
	warm := begin(t, s, 101, 1, hot, start-ms)
	require.NoError(t, warm.Record(meter.Event{ID: 1, Sent: start, End: start + ms, Outcome: "ok"}))
	late := begin(t, s, 101, 2, hot, boundary-ms)
	current := begin(t, s, 101, 3, "tcp/heartbeat", boundary)
	require.NoError(t, current.Record(meter.Event{ID: 3, End: boundary, Outcome: "missed_busy"}))
	require.NoError(t, late.Record(meter.Event{ID: 2, Sent: boundary, End: boundary - ms + time.Second, Outcome: "timeout"}))
	first := seal(t, s, 0, 1)
	require.Equal(t, start, first.Start)
	require.Equal(t, 1, first.Groups[0].Timeout)
	require.Equal(t, 1, first.Groups[0].Schedule[ms])
	d, err := late.Late(boundary + 2*time.Second)
	require.NoError(t, err)
	require.True(t, d.Sealed)
	require.Equal(t, 0, d.Index)
	require.Equal(t, hot, d.Group)
	require.Equal(t, 2*time.Second+ms, d.Elapsed)
	require.Zero(t, first.Groups[0].Late)
	next := seal(t, s, 1, 1)
	require.Equal(t, 1, next.Groups[0].MissedBusy)
	require.False(t, next.Passed())
	require.NoError(t, s.Close())
}

func TestMeterAgreementAndSchedule(t *testing.T) {
	t.Parallel()
	c := config(1)
	s := open(t, c)
	slots := make([]meter.Slot, 0, 8)
	events := make([]meter.Event, 0, 8)
	for i, out := range []string{"ok", "rejected", "error", "timeout", "missed_busy", "missed_late", "ok", "ok"} {
		id := int64(i + 1)
		due := c.Warmup + time.Duration(i)*2*time.Second
		slot := meter.Slot{ID: id, Due: due, Group: hot}
		e := meter.Event{ID: id, Sent: due + 20*ms, End: due + 50*ms + 1, Outcome: out}
		switch i {
		case 3, 6:
			e.End = due + time.Second
		case 4, 5:
			e.Sent = 0
		case 7:
			e.End = due + time.Second + 1
		}
		slots = append(slots, slot)
		events = append(events, e)
		require.NoError(t, begin(t, s, 1, id, hot, due).Record(e))
	}
	want, err := meter.Evaluate(slots, events, Width)
	require.NoError(t, err)
	got := seal(t, s, 0, len(events)).Groups[0]
	require.Equal(t, 6, got.Schedule[20*ms])
	require.Equal(t, map[time.Duration]int{50*ms + Bucket: 1, time.Second: 1}, got.Histogram)
	want[0].Histogram = got.Histogram
	require.Equal(t, want[0], got.Report)
	require.NoError(t, s.Close())
}

func TestConcurrentStreams(t *testing.T) {
	t.Parallel()
	c := config(1, 2, 3, 4)
	s := open(t, c)
	var wg sync.WaitGroup
	for _, uid := range c.UIDs {
		wg.Go(func() {
			for i := range 750 {
				due := c.Warmup + time.Duration(i)*40*ms
				id := int64(i + 1)
				v, err := s.Begin(uid, meter.Slot{ID: id, Due: due, Group: hot})
				if err != nil {
					t.Error(err)
					return
				}
				if err = v.Record(meter.Event{ID: id, Sent: due, End: due + ms, Outcome: "ok"}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	w := seal(t, s, 0, 3000)
	require.True(t, w.Passed())
	require.Equal(t, 3000, w.Groups[0].OK)
	require.Equal(t, 3000, w.Groups[0].Histogram[ms])
	require.NoError(t, s.Close())
}

func TestDisconnectNeverCountsAsRefusal(t *testing.T) {
	t.Parallel()
	c := config(8)
	s := open(t, c)
	due := c.Warmup
	v := begin(t, s, 8, 1, hot, due)
	require.ErrorIs(t, v.Record(meter.Event{ID: 1, Sent: due, End: due + 2*time.Second, Outcome: "disconnect"}), ErrDisconnect)
	_, err := s.Begin(8, meter.Slot{ID: 2, Group: hot, Due: due + 3*time.Second})
	require.ErrorIs(t, err, ErrDisconnect)
	w := seal(t, s, 0, 1)
	require.False(t, w.Passed())
	require.Equal(t, 1, w.Groups[0].Errors)
	require.Zero(t, w.Groups[0].Rejected+w.Groups[0].Late+w.Groups[0].Timeout)
	require.True(t, errors.Is(s.Close(), ErrDisconnect))
}

func TestLostEvidenceNeverPasses(t *testing.T) {
	t.Parallel()
	c := config(8)
	c.Windows = 2
	due := c.Warmup
	for _, name := range []string{"missing-window", "missing-slot", "missing-terminal", "duplicate-reply", "wrong-id", "overdue-send", "wrong-window", "future", "premature-timeout", "duplicate-plan", "wrong-uid"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := open(t, c)
			v := begin(t, s, 8, 1, hot, due)
			e := meter.Event{ID: 1, Sent: due, End: due + ms, Outcome: "ok"}
			var err error
			switch name {
			case "missing-window":
				require.NoError(t, v.Record(e))
				seal(t, s, 0, 1)
				err = s.Close()
			case "missing-slot":
				require.NoError(t, v.Record(e))
				_, err = s.Seal(0, 2)
			case "missing-terminal":
				_, err = s.Seal(0, 1)
			case "duplicate-reply":
				require.NoError(t, v.Record(e))
				err = v.Record(e)
			case "wrong-id":
				e.ID++
				err = v.Record(e)
			case "overdue-send":
				e.Sent = due + time.Second
				e.End = e.Sent
				err = v.Record(e)
			case "wrong-window":
				_, err = s.Seal(1, 1)
			case "future":
				_, err = s.Begin(8, meter.Slot{ID: 2, Group: hot, Due: due + 2*Width})
			case "premature-timeout":
				e.Outcome = "timeout"
				err = v.Record(e)
			case "duplicate-plan":
				_, err = s.Begin(8, meter.Slot{ID: 1, Group: hot, Due: due})
			case "wrong-uid":
				_, err = s.Begin(7, meter.Slot{ID: 2, Group: hot, Due: due})
			}
			require.Error(t, err)
			require.Error(t, s.Close())
		})
	}
}

func TestSynchronousBatchNeedsEveryHotReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		span    time.Duration
		aligned bool
	}{
		{"boundary", 2 * ms, true}, {"too-wide", 2*ms + 1, false}, {"unsent", ms, false}, {"changed-reader", ms, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := config(1, 2, 3, 4)
			c.Burst = true
			s := open(t, c)
			for i := range 30 {
				due := c.Warmup + time.Duration(i)*time.Second
				id := int64(i + 1)
				cold := int64(4)
				if tc.name == "changed-reader" && i == 9 {
					cold = 3
				}
				for _, uid := range c.UIDs {
					group := "ws/detail/hot"
					delay := tc.span
					if uid == 1 {
						group = hot
						delay = 0
					}
					if uid == cold {
						group = "ws/detail/cold"
						delay = 15 * ms
					}
					e := meter.Event{ID: id, Sent: due + delay, End: due + delay + ms, Outcome: "ok"}
					if tc.name == "unsent" && uid == 2 && i == 9 {
						e.Sent = 0
						e.Outcome = "missed_late"
					}
					require.NoError(t, begin(t, s, uid, id, group, due).Record(e))
				}
			}
			w := seal(t, s, 0, 120)
			require.Len(t, w.Groups, 3)
			require.Len(t, w.Bursts, 30)
			require.Equal(t, tc.span, w.Bursts[0].Span())
			require.Equal(t, tc.aligned, w.Synchronized())
			require.Equal(t, tc.aligned, w.Passed())
			require.NoError(t, s.Close())
		})
	}
}

func TestLateDiagnosticOnce(t *testing.T) {
	t.Parallel()
	c := config(1)
	s := open(t, c)
	due := c.Warmup
	v := begin(t, s, 1, 1, hot, due)
	require.NoError(t, v.Record(meter.Event{ID: 1, Sent: due, End: due + time.Second, Outcome: "timeout"}))
	d, err := v.Late(due + time.Second + 1)
	require.NoError(t, err)
	require.False(t, d.Sealed)
	g := seal(t, s, 0, 1).Groups[0]
	require.Equal(t, 1, g.Late)
	require.Equal(t, 1, g.Timeout)
	require.Empty(t, g.Histogram)
	_, err = v.Late(due + time.Second + ms)
	require.ErrorIs(t, err, ErrEvidence)
	require.ErrorIs(t, s.Close(), ErrEvidence)
}

func TestIndependentRejectionsAndDisconnect(t *testing.T) {
	t.Parallel()
	c := config(1)
	s := open(t, c)
	for i, out := range []string{"busy", "full", "ok"} {
		due := c.Warmup + time.Duration(i)*time.Second
		id := int64(i + 1)
		require.NoError(t, begin(t, s, 1, id, hot, due).Record(meter.Event{ID: id, Sent: due, End: due + ms, Outcome: out}))
	}
	require.ErrorIs(t, s.Disconnect(1, c.Warmup+3*time.Second), ErrDisconnect)
	w := seal(t, s, 0, 3)
	g := w.Groups[0]
	require.Equal(t, 2, g.Rejected)
	require.Equal(t, 1, g.Busy)
	require.Equal(t, 1, g.Full)
	require.Equal(t, 1, g.OK)
	require.Equal(t, 1, w.Drops)
	require.False(t, w.Passed())
	require.ErrorIs(t, s.Close(), ErrDisconnect)
}

func TestFlowDeadlineAndIndependentHeartbeat(t *testing.T) {
	t.Parallel()
	c := config(2)
	s := open(t, c)
	for i, group := range []string{"ws/flow/hot", "ws/approve/hot", "ws/heartbeat", "ws/flow/hot"} {
		due := c.Warmup + time.Duration(i)*3*time.Second
		id := int64(i + 1)
		d := []time.Duration{2 * time.Second, time.Second + 1, ms + 1, 2*time.Second + 1}[i]
		require.NoError(t, begin(t, s, 2, id, group, due).Record(meter.Event{ID: id, Sent: due + 1, End: due + d, Outcome: "ok"}))
	}
	w := seal(t, s, 0, 4)
	require.False(t, w.Passed())
	require.Equal(t, 1, w.Groups[0].Timeout)
	require.Equal(t, 1, w.Groups[1].OK)
	require.Equal(t, 2*time.Second, w.Groups[1].Max)
	require.Equal(t, 1, w.Groups[1].Late)
	require.Equal(t, 1, w.Groups[1].Timeout)
	require.Equal(t, ms+Bucket, w.Groups[2].P99)
	require.Equal(t, 1, w.Groups[2].Schedule[Bucket])
	require.Equal(t, 1, w.Users[0].Business)
	require.Zero(t, w.Users[0].BusinessOK)
	require.NoError(t, s.Close())
}

func TestStreamingReleasesSealedFrames(t *testing.T) {
	t.Parallel()
	c := config(7)
	c.Windows = int(24 * time.Hour / Width)
	s := open(t, c)
	for i := range c.Windows {
		start := c.Warmup + time.Duration(i)*Width
		for j := range 6 {
			due := start + time.Duration(j)*5*time.Second
			id := int64(6*i + j + 1)
			require.NoError(t, begin(t, s, 7, id, "ws/heartbeat", due).Record(meter.Event{ID: id, Sent: due, End: due + ms, Outcome: "ok"}))
		}
		w := seal(t, s, i, 6)
		require.Equal(t, start, w.Start)
		require.True(t, w.Passed())
		require.Empty(t, s.live)
	}
	require.NoError(t, s.Close())
}

func TestBusinessThresholdAndHeartbeatSeparation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		n      int
		d      time.Duration
		passed bool
	}{
		{20, 50 * ms, true}, {19, 50 * ms, false}, {20, 50*ms + 1, false},
	} {
		c := config(1)
		s := open(t, c)
		beat := begin(t, s, 1, 1, "tcp/heartbeat", c.Warmup)
		require.NoError(t, beat.Record(meter.Event{ID: 1, Sent: c.Warmup, End: c.Warmup + 80*ms, Outcome: "ok"}))
		for i := range tc.n {
			id := int64(i + 2)
			due := c.Warmup + time.Duration(i+1)*time.Second
			e := meter.Event{ID: id, Sent: due, End: due + tc.d, Outcome: "ok"}
			if i == 0 {
				e.Sent = 0
				e.Outcome = "missed_busy"
			}
			require.NoError(t, begin(t, s, 1, id, hot, due).Record(e))
		}
		w := seal(t, s, 0, tc.n+1)
		require.Equal(t, tc.passed, w.Passed())
		require.True(t, w.Groups[1].Passed)
		require.NoError(t, s.Close())
	}
}

func TestDuplicateTickWithNewID(t *testing.T) {
	t.Parallel()
	c := config(1)
	s := open(t, c)
	begin(t, s, 1, 1, hot, c.Warmup)
	_, err := s.Begin(1, meter.Slot{ID: 2, Due: c.Warmup, Group: hot})
	require.ErrorIs(t, err, ErrEvidence)
}

func TestProtocolErrorsAndDueSecond(t *testing.T) {
	t.Parallel()
	c := config(7)
	s := open(t, c)
	for i, outcome := range []string{"duplicate", "mismatch", "missed_late", "missed_busy"} {
		id := int64(i + 1)
		due := c.Warmup + time.Duration(i+1)*time.Second - ms
		event := meter.Event{ID: id, Sent: due + 2*ms + 1, End: due + 5*ms, Outcome: outcome}
		if i >= 2 {
			event.Sent = 0
		}
		require.NoError(t, begin(t, s, 7, id, hot, due).Record(event))
	}
	w := seal(t, s, 0, 4)
	require.False(t, w.Passed())
	g := w.Groups[0]
	require.Equal(t, 1, g.Mismatch)
	require.Equal(t, 1, g.Duplicate)
	require.Equal(t, 2, g.Errors)
	require.Zero(t, g.Rejected+g.Late+g.OK+g.Timeout)
	require.Equal(t, Dispatch{Sent: 1, MaxLag: 2*ms + 1, Schedule: map[time.Duration]int{2*ms + Bucket: 1}}, g.Seconds[0])
	require.Equal(t, 2, g.Schedule[2*ms+Bucket])
	require.Equal(t, Dispatch{MissedLate: 1}, g.Seconds[2])
	require.Equal(t, Dispatch{MissedBusy: 1}, g.Seconds[3])
	require.True(t, g.consistent())
	require.NoError(t, s.Close())
}

func TestMissingReaderAndChangedProtocol(t *testing.T) {
	t.Parallel()
	c := config(3, 4)
	s := open(t, c)
	v := begin(t, s, 3, 1, hot, c.Warmup)
	require.NoError(t, v.Record(meter.Event{ID: 1, Sent: c.Warmup, End: c.Warmup + ms, Outcome: "ok"}))
	_, err := s.Seal(0, 1)
	require.ErrorIs(t, err, ErrEvidence)
	s = open(t, c)
	begin(t, s, 3, 1, hot, c.Warmup)
	_, err = s.Begin(3, meter.Slot{ID: 2, Due: c.Warmup + time.Second, Group: "ws/heartbeat"})
	require.ErrorIs(t, err, ErrEvidence)
}

func TestLateConcurrentWithSeal(t *testing.T) {
	t.Parallel()
	c := config(7)
	c.Windows = 32
	s := open(t, c)
	for i := range c.Windows {
		due := c.Warmup + time.Duration(i)*Width + Width - ms
		id := int64(i + 1)
		v := begin(t, s, 7, id, hot, due)
		require.NoError(t, v.Record(meter.Event{ID: id, Sent: due, End: due + time.Second, Outcome: "timeout"}))
		var d Diagnostic
		var err error
		var wg sync.WaitGroup
		wg.Go(func() { d, err = v.Late(due + 2*time.Second) })
		w := seal(t, s, i, 1)
		wg.Wait()
		require.NoError(t, err)
		require.Equal(t, i, d.Index)
		require.Equal(t, 1, w.Groups[0].Timeout)
		require.Zero(t, w.Groups[0].OK)
		require.Equal(t, d.Sealed, w.Groups[0].Late == 0)
	}
	require.NoError(t, s.Close())
}
