package ownership

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func testBoot(t *testing.T) *boot {
	t.Helper()
	_, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	now := time.Now()
	return &boot{id: "local", sent: now, deadline: expiry(now, leaseSeconds), cancel: cancel}
}

func TestLeaseDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		time.Sleep(time.Second)
		sent := time.Now()
		time.Sleep(time.Second)
		n.confirm(sent, 10)
		n.confirm(sent.Add(-time.Millisecond), leaseSeconds)
		if !n.deadline.Equal(sent.Add(7*time.Second)) || !n.Valid() {
			t.Fatal("must use send time and reject reordered responses")
		}
		time.Sleep(time.Until(n.deadline))
		n.confirm(time.Now().Add(-time.Second), leaseSeconds)
		if n.Valid() {
			t.Fatal("late renewal revived boot")
		}
	})
}

func TestProgressDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		Progress(n)
		time.Sleep(stallLimit / 2)
		n.confirm(time.Now(), leaseSeconds)
		time.Sleep(stallLimit / 2)
		Progress(n)
		if n.Valid() {
			t.Fatal("resumed business loop revived boot")
		}
	})
}

func TestIndependentProbes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		second, healthy bool
		retire          bool
	}{
		{"one", false, false, false}, {"two", true, false, true}, {"partial", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				n := testBoot(t)
				for i := 0; i <= 4; i++ {
					Observe(n, "one", false)
					if tc.second {
						Observe(n, "two", false)
					}
					if tc.healthy {
						Observe(n, "three", true)
					}
					n.confirm(time.Now(), leaseSeconds)
					if n.eligible() == (tc.retire && i == 4) {
						t.Fatalf("wrong eligibility after %d intervals", i)
					}
					time.Sleep(renewInterval)
				}
			})
		})
	}
}

func TestStaleProbesAndRetirement(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		Observe(n, "one", false)
		Observe(n, "two", false)
		time.Sleep(probeFresh + time.Second)
		if !n.eligible() || len(n.probes) != 0 {
			t.Fatal("offline observers must abstain")
		}
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() { Progress(n); Observe(n, "one", true); n.confirm(time.Now(), leaseSeconds) })
			wg.Go(n.Retire)
		}
		wg.Wait()
		if n.Valid() {
			t.Fatal("retirement not terminal")
		}
	})
}

func BenchmarkNodeValid(b *testing.B) {
	n := &boot{deadline: time.Now().Add(time.Hour)}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if !n.Valid() {
				b.Error("unexpected expiry")
			}
		}
	})
}
