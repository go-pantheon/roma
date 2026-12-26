package windows

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/stretchr/testify/require"
)

func configs() (Config, Config, Config) {
	one := config(2, 1)
	a, b := config(1), config(2)
	a.Run, b.Run = "pair", "pair"
	a.Driver, b.Driver = "a", "b"
	a.Origin += int64(time.Hour)
	b.Origin = a.Origin
	return one, a, b
}

func sample(t *testing.T, c Config, n int, latency func(int64, int) time.Duration) Sample {
	t.Helper()
	s := open(t, c)
	for _, uid := range c.UIDs {
		for i := range n {
			due := c.Warmup + time.Duration(i)*100*ms
			id := int64(i + 1)
			v := begin(t, s, uid, id, hot, due)
			e := meter.Event{ID: id, Sent: due, End: due + latency(uid, i), Outcome: "ok"}
			require.NoError(t, v.Record(e))
		}
	}
	w := seal(t, s, 0, n*len(c.UIDs))
	require.NoError(t, s.Close())
	data, err := json.Marshal(w)
	require.NoError(t, err)
	var fromDisk Window
	require.NoError(t, json.Unmarshal(data, &fromDisk))
	peak := 0.7
	return Sample{Window: fromDisk, Peak: &peak}
}

func ten(int64, int) time.Duration { return 10 * ms }

func TestMergeUsesCumulativeBuckets(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	baseline := sample(t, one, 50, ten)
	left := sample(t, a, 50, ten)
	right := sample(t, b, 50, func(_ int64, i int) time.Duration {
		if i == 49 {
			return 90 * ms
		}
		return 10 * ms
	})
	require.Equal(t, 90*ms, right.Groups[0].P99)
	c, err := NewComparison(one, a, b)
	require.NoError(t, err)
	merged, v, err := c.Add(baseline, left, right)
	require.NoError(t, err)
	require.True(t, v.Valid)
	require.True(t, v.Passed)
	require.Equal(t, 10*ms, v.Dual.P99)
	require.Equal(t, 100, v.Dual.OK)
	require.Equal(t, 100.0/30, v.Dual.RPS)
	require.Equal(t, map[time.Duration]int{10 * ms: 99, 90 * ms: 1}, merged.Groups[0].Histogram)
	require.Equal(t, 100, merged.Groups[0].Schedule[0])
	require.Equal(t, 20, merged.Groups[0].Seconds[0].Sent)
	require.True(t, merged.Groups[0].consistent())
	require.Equal(t, 90*ms, merged.Groups[0].Max)
	require.Equal(t, 50, left.Groups[0].Histogram[10*ms])
	merged.Groups[0].Histogram[10*ms] = 0
	final, err := c.Close()
	require.NoError(t, err)
	require.Equal(t, v, final)
}

func TestRelativeThresholdsAndResources(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	baseline := sample(t, one, 50, ten)
	for _, tc := range []struct {
		d     time.Duration
		peak  float64
		valid bool
	}{
		{11 * ms, 0.7, true}, {11*ms + 1, 0.7, false}, {9 * ms, 0.7, true}, {8 * ms, 0.7, false}, {10 * ms, 0.70001, false},
	} {
		f := func(int64, int) time.Duration { return tc.d }
		left, right := sample(t, a, 50, f), sample(t, b, 50, f)
		left.Peak = &tc.peak
		c, err := NewComparison(one, a, b)
		require.NoError(t, err)
		_, v, err := c.Add(baseline, left, right)
		require.NoError(t, err)
		require.Equal(t, tc.valid, v.Valid)
		final, err := c.Close()
		require.NoError(t, err)
		require.Equal(t, tc.valid, final.Valid)
	}
}

func TestRejectsInvalidPartitionAndClock(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*Config, *Config){
		func(a, b *Config) { b.UIDs = []int64{1} },
		func(a, b *Config) { a.UIDs = []int64{1, 1} },
		func(a, b *Config) { b.UIDs = []int64{3} },
		func(a, b *Config) { a.Driver = b.Driver },
		func(a, b *Config) { a.Origin++ },
		func(a, b *Config) { a.Run = "other" },
		func(a, b *Config) { a.Plan = "other" },
		func(a, b *Config) { a.Warmup++ },
		func(a, b *Config) { a.Burst = true },
	} {
		one, a, b := configs()
		change(&a, &b)
		_, err := NewComparison(one, a, b)
		require.Error(t, err)
	}
}

func TestMergeRejectsMutatedEvidence(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	baseline := sample(t, one, 50, ten)
	left := sample(t, a, 50, ten)
	for name, mutate := range map[string]func(*Sample){
		"duplicate UID":  func(r *Sample) { r.Users[0].UID = 1 },
		"lost UID":       func(r *Sample) { r.Users = nil },
		"wrong window":   func(r *Sample) { r.Index++ },
		"wrong time":     func(r *Sample) { r.Start++ },
		"other driver":   func(r *Sample) { r.Driver = a.Driver },
		"other run":      func(r *Sample) { r.Run = one.Run },
		"other buckets":  func(r *Sample) { r.Resolution++ },
		"invalid count":  func(r *Sample) { r.Groups[0].OK++ },
		"bad histogram":  func(r *Sample) { r.Groups[0].Histogram[10*ms]-- },
		"forged p99":     func(r *Sample) { r.Groups[0].P99 = ms },
		"shifted second": func(r *Sample) { r.Groups[0].Seconds[0].Sent--; r.Groups[0].Seconds[1].Sent++ },
		"missing second": func(r *Sample) { r.Groups[0].Seconds = r.Groups[0].Seconds[:29] },
		"extra send":     func(r *Sample) { r.Groups[0].Seconds[0].Sent++ },
		"false lag":      func(r *Sample) { r.Groups[0].Seconds[0].MaxLag = ms },
		"wrong failure":  func(r *Sample) { r.Groups[0].Mismatch++ },
		"lost schedule":  func(r *Sample) { r.Groups[0].Schedule = nil },
		"plan drift":     func(r *Sample) { r.Users[0].Digest = "changed" },
		"no peak":        func(r *Sample) { r.Peak = nil },
		"NaN":            func(r *Sample) { *r.Peak = math.NaN() },
		"doubled plan":   func(r *Sample) { *r = sample(t, b, 100, ten) },
	} {
		r := sample(t, b, 50, ten)
		mutate(&r)
		c, err := NewComparison(one, a, b)
		require.NoError(t, err)
		_, _, err = c.Add(baseline, left, r)
		require.Error(t, err, name)
		_, err = c.Close()
		require.Error(t, err, name)
	}
}

func TestBothMissingAndReplayingWindowInvalidateRun(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	c, err := NewComparison(one, a, b)
	require.NoError(t, err)
	_, err = c.Close()
	require.Error(t, err)
	c, err = NewComparison(one, a, b)
	require.NoError(t, err)
	s, x, y := sample(t, one, 10, ten), sample(t, a, 10, ten), sample(t, b, 10, ten)
	_, _, err = c.Add(s, x, y)
	require.NoError(t, err)
	_, _, err = c.Add(s, x, y)
	require.Error(t, err)
	_, err = c.Close()
	require.Error(t, err)
}

func replay(t *testing.T, c Config, misses int) []Sample {
	t.Helper()
	s := open(t, c)
	samples := make([]Sample, 0, c.Windows)
	for i := range c.Windows {
		for _, uid := range c.UIDs {
			start := c.Warmup + time.Duration(i)*Width
			for j := range 50 {
				due := start + time.Duration(j)*500*ms
				id := int64(i*51 + j + 1)
				e := meter.Event{ID: id, Sent: due, End: due + 10*ms, Outcome: "ok"}
				if i == 0 && j < misses {
					e.Outcome = "missed_late"
					e.Sent = 0
				}
				require.NoError(t, begin(t, s, uid, id, hot, due).Record(e))
			}
			beat := start + 27*time.Second
			id := int64(i*51 + 51)
			require.NoError(t, begin(t, s, uid, id, "tcp/heartbeat", beat).Record(meter.Event{ID: id, Sent: beat, End: beat + ms, Outcome: "ok"}))
		}
		peak := 0.45
		samples = append(samples, Sample{Window: seal(t, s, i, len(c.UIDs)*51), Peak: &peak})
	}
	require.NoError(t, s.Close())
	return samples
}

func TestWindowThroughputAndAggregate(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	one.Windows, a.Windows, b.Windows = 2, 2, 2
	baseline := replay(t, one, 0)
	for _, misses := range []int{2, 5, 6} {
		left, right := replay(t, a, misses), replay(t, b, misses)
		c, err := NewComparison(one, a, b)
		require.NoError(t, err)
		for i := range 2 {
			w, v, err := c.Add(baseline[i], left[i], right[i])
			require.NoError(t, err)
			require.Equal(t, 100, v.Single.OK)
			require.Equal(t, 2, w.Groups[1].OK)
			require.Equal(t, i == 1 || misses <= 5, v.ThroughputOK)
			require.Equal(t, i == 1 || misses <= 2, v.Passed)
		}
		v, err := c.Close()
		require.NoError(t, err)
		require.Equal(t, 200-2*misses, v.Dual.OK)
		require.Equal(t, float64(200-2*misses)/60, v.Dual.RPS)
		require.Equal(t, misses <= 5, v.Valid)
		require.Equal(t, misses <= 2, v.Passed)
	}
}

func TestOmittedMiddleWindowAndScheduleDrift(t *testing.T) {
	t.Parallel()
	one, a, b := configs()
	one.Windows, a.Windows, b.Windows = 3, 3, 3
	s, x, y := replay(t, one, 0), replay(t, a, 0), replay(t, b, 0)
	c, err := NewComparison(one, a, b)
	require.NoError(t, err)
	_, _, err = c.Add(s[0], x[0], y[0])
	require.NoError(t, err)
	_, _, err = c.Add(s[2], x[2], y[2])
	require.ErrorIs(t, err, ErrEvidence)
	_, err = c.Close()
	require.ErrorIs(t, err, ErrEvidence)
	c, err = NewComparison(one, a, b)
	require.NoError(t, err)
	y[0].Users[0].Digest = y[1].Users[0].Digest
	_, _, err = c.Add(s[0], x[0], y[0])
	require.ErrorIs(t, err, ErrEvidence)
}
