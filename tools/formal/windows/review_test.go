package windows

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/stretchr/testify/require"
)

func visitorPart(t *testing.T, offset, misses int) Window {
	t.Helper()
	c := config()
	for i := range 8 {
		c.UIDs = append(c.UIDs, int64(offset+i+1))
	}
	s := open(t, c)
	for _, uid := range c.UIDs {
		var id int64
		for i := range 30 {
			due := c.Warmup + time.Duration(i)*time.Second
			id++
			e := meter.Event{ID: id, Outcome: "ok", Sent: due, End: due + ms}
			if misses > 0 {
				misses--
				e.Outcome = "missed_late"
				e.Sent = 0
			}
			require.NoError(t, begin(t, s, uid, id, "tcp/detail/spread", due).Record(e))
			if i%5 == 0 {
				id++
				due += 2 * ms
				require.NoError(t, begin(t, s, uid, id, "tcp/heartbeat", due).Record(meter.Event{ID: id, Sent: due, End: due + ms, Outcome: "ok"}))
			}
		}
	}
	w := seal(t, s, 0, 8*36)
	for i := range w.Users {
		w.Users[i].WarmBeat = 24
		w.Users[i].WarmOK = 120
	}
	require.True(t, w.ValidVisitors())
	return w
}

func TestMergedBudgetAndWarmup(t *testing.T) {
	t.Parallel()
	left, right := visitorPart(t, 0, 13), visitorPart(t, 8, 0)
	require.False(t, left.Passed())
	require.True(t, Combined(left, &right).Passed())
	left.Users[0].WarmOK = 70
	left.Users[0].WarmMissedLate = 50
	require.True(t, left.ValidVisitors())
	require.False(t, left.WarmPassed())
	require.True(t, Combined(left, &right).WarmPassed())
	left.Users[0].WarmOK = 23
	left.Users[0].WarmMissedLate = 97
	require.False(t, Combined(left, &right).WarmPassed())
	left.Users[0].WarmBeat = 23
	require.False(t, left.ValidVisitors())
}

func TestCumulativeCausalityAndEmptyQuantile(t *testing.T) {
	t.Parallel()
	c := config(1)
	s := open(t, c)
	for i, lag := range []time.Duration{ms, 2 * ms, 10 * ms} {
		id := int64(i + 1)
		due := c.Warmup + time.Duration(i)*100*ms
		require.NoError(t, begin(t, s, 1, id, hot, due).Record(meter.Event{ID: id, Sent: due + lag, End: due + lag, Outcome: "ok"}))
	}
	g := seal(t, s, 0, 3).Groups[0]
	require.True(t, g.Valid())
	g.MaxOKLag--
	g.Seconds[0].MaxOKLag--
	require.False(t, g.Valid(), "all sends in the last bucket succeeded")
	g.MaxOKLag++
	g.Seconds[0].MaxOKLag++
	for _, hist := range []map[time.Duration]int{g.Schedule, g.OKSchedule, g.Seconds[0].Schedule, g.Seconds[0].OKSchedule} {
		delete(hist, ms)
		hist[3*ms] = 1
	}
	require.False(t, g.Valid(), "same maxima but completion before dispatch")
	zero := newGroup(hot, 0)
	zero.flow("rejected", 0)
	zero.finish()
	data, err := json.Marshal(zero)
	require.NoError(t, err)
	require.Contains(t, string(data), `"P99":null`)
	require.False(t, zero.Passed)
}
