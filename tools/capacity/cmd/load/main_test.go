package main

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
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
