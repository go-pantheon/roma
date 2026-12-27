package ownership

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
)

const (
	testProbePrefix = "/round/"
	testProbeRev    = 2
)

func probeRow(source, val string, lease int64) *mvccpb.KeyValue {
	return &mvccpb.KeyValue{
		Key:         []byte(testProbePrefix + source),
		Value:       []byte(val),
		Lease:       lease,
		ModRevision: testProbeRev,
	}
}

// buildThreeObserverDangerousState advances virtual time via real probeRound.consume
// while renewing the lease so g1/g2 have continuous failures >= stallLimit and g3 has
// a fresh failure < stallLimit.
func buildThreeObserverDangerousState(t *testing.T, n *boot, leases map[int64]string) {
	t.Helper()
	// 6 rounds x 2s = 12s: g1 and g2 fail throughout; g3 is healthy until t=10s,
	// then starts failing at t=10s and stays fresh at t=12s (failing age 2s < 12s).
	for step := range 7 {
		g3Val := n.id
		if step >= 5 {
			g3Val = "peer"
		}
		rows := []*mvccpb.KeyValue{
			probeRow("g1", "peer", 1),
			probeRow("g2", "peer", 2),
			probeRow("g3", g3Val, 3),
		}
		r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
		if !r.consume(n, rows, leases) {
			t.Fatalf("step %d: consume returned false", step)
		}
		n.confirm(time.Now(), leaseSeconds)
		if !n.eligible() {
			t.Fatalf("step %d: retired on valid state", step)
		}
		if step < 6 {
			time.Sleep(2 * time.Second)
		}
	}
}

func TestProbeBatchThreeStateTransition(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		leases := map[int64]string{1: "g1", 2: "g2", 3: "g3"}
		buildThreeObserverDangerousState(t, n, leases)

		// Old complete state: g1/g2 failing >= stallLimit, g3 freshly failing < stallLimit.
		if !n.eligible() || !n.Valid() {
			t.Fatal("old complete state must not retire")
		}

		// Intermediate half-round counterexample: removing g3 before applying g1=healthy
		// would leave only g1/g2 failing >= stallLimit and falsely trigger retirement.
		mid := testBoot(t)
		n.mu.Lock()
		mid.probes = map[string]observation{
			"g1": n.probes["g1"],
			"g2": n.probes["g2"],
		}
		n.mu.Unlock()
		if mid.eligible() || mid.Valid() {
			t.Fatal("half-round intermediate counterexample must trigger retirement")
		}

		// New complete round via real consume: g3 absent, g1 healthy, g2 still failing.
		time.Sleep(2 * time.Second)
		n.confirm(time.Now(), leaseSeconds)
		rows := []*mvccpb.KeyValue{
			probeRow("g1", n.id, 1),
			probeRow("g2", "peer", 2),
		}
		r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
		if !r.consume(n, rows, leases) {
			t.Fatal("new round consume returned false")
		}
		if !n.eligible() || !n.Valid() {
			t.Fatal("new complete state must not retire")
		}

		// Verify atomic snapshot consistency: g3 removed, g1 vetoed, g2 retained streak, same timestamp.
		n.mu.Lock()
		defer n.mu.Unlock()
		if len(n.probes) != 2 {
			t.Fatalf("expected 2 probes after round, got %v", n.probes)
		}
		if _, ok := n.probes["g3"]; ok {
			t.Fatal("absent failing observer g3 was not cleared")
		}
		p1, p2 := n.probes["g1"], n.probes["g2"]
		if !p1.failingSince.IsZero() {
			t.Fatalf("healthy g1 retained failingSince: %v", p1.failingSince)
		}
		if p2.failingSince.IsZero() {
			t.Fatal("failing g2 lost failingSince")
		}
		if !p1.at.Equal(p2.at) {
			t.Fatalf("round snapshot timestamps diverged: g1=%v g2=%v", p1.at, p2.at)
		}
	})
}

func pollEligibleUntilStop(n *boot, stop, retired, badSnapshot *atomic.Bool, ready chan<- struct{}) {
	ready <- struct{}{}
	for !stop.Load() {
		if !n.eligible() {
			retired.Store(true)
		}
		n.mu.Lock()
		_, hasG3 := n.probes["g3"]
		p1, hasG1 := n.probes["g1"]
		if !hasG3 && hasG1 && !p1.failingSince.IsZero() {
			badSnapshot.Store(true)
		}
		n.mu.Unlock()
		runtime.Gosched()
	}
}

func runConcurrentConsumeRound(t *testing.T, round int, leases map[int64]string, nextRows []*mvccpb.KeyValue) {
	t.Helper()
	n := testBoot(t)
	buildThreeObserverDangerousState(t, n, leases)
	time.Sleep(2 * time.Second)
	n.confirm(time.Now(), leaseSeconds)

	var stop atomic.Bool
	var retired atomic.Bool
	var badSnapshot atomic.Bool
	var wg sync.WaitGroup
	ready := make(chan struct{}, 2)

	for range 2 {
		wg.Go(func() {
			pollEligibleUntilStop(n, &stop, &retired, &badSnapshot, ready)
		})
	}
	<-ready
	<-ready

	r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
	consumed := r.consume(n, nextRows, leases)
	stop.Store(true)
	wg.Wait()

	if !consumed {
		t.Fatalf("round %d: consume returned false", round)
	}
	if retired.Load() || !n.Valid() {
		t.Fatalf("round %d: concurrent eligible saw half-round vote and retired boot", round)
	}
	if badSnapshot.Load() {
		t.Fatalf("round %d: observed inconsistent snapshot (g3 cleared before g1 healthy)", round)
	}
}

func TestProbeBatchConcurrentConsumeAndEligible(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		leases := map[int64]string{1: "g1", 2: "g2", 3: "g3"}
		nextRows := []*mvccpb.KeyValue{
			probeRow("g1", "local", 1),
			probeRow("g2", "peer", 2),
		}
		for round := range 40 {
			runConcurrentConsumeRound(t, round, leases, nextRows)
		}
	})
}

func TestProbeBatchFullFailureStillRetires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		leases := map[int64]string{1: "g1", 2: "g2"}
		failRows := []*mvccpb.KeyValue{
			probeRow("g1", "peer", 1),
			probeRow("g2", "peer", 2),
		}
		for step := range 7 {
			r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
			r.consume(n, failRows, leases)
			n.confirm(time.Now(), leaseSeconds)
			eligible := n.eligible()
			if step < 6 && !eligible {
				t.Fatalf("step %d: retired before stallLimit", step)
			}
			if step == 6 && eligible {
				t.Fatal("failed to retire after full continuous stallLimit failures")
			}
			if step < 6 {
				time.Sleep(2 * time.Second)
			}
		}
		if n.Valid() {
			t.Fatal("boot remained valid after retirement")
		}
		// Retired boot must never revive on subsequent healthy consume or Observe.
		healthyRows := []*mvccpb.KeyValue{
			probeRow("g1", n.id, 1),
			probeRow("g2", n.id, 2),
		}
		r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
		r.consume(n, healthyRows, leases)
		Observe(n, "g1", true)
		if n.Valid() || n.eligible() {
			t.Fatal("retired boot was revived by healthy probe")
		}
	})
}

func TestProbeBatchDisconnectResetAndHealthyRetention(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		leases := map[int64]string{1: "g1", 2: "g2", 3: "g3"}

		// Start failing streak for g1 and g2, plus healthy g3.
		r0 := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
		r0.consume(n, []*mvccpb.KeyValue{
			probeRow("g1", "peer", 1),
			probeRow("g2", "peer", 2),
			probeRow("g3", n.id, 3),
		}, leases)
		n.confirm(time.Now(), leaseSeconds)
		time.Sleep(2 * time.Second)

		// Empty round clears failed g1/g2 while retaining fresh healthy g3.
		rEmpty := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
		if rEmpty.consume(n, nil, leases) {
			t.Fatal("empty round must return false")
		}
		n.mu.Lock()
		_, hasG1 := n.probes["g1"]
		_, hasG2 := n.probes["g2"]
		p3, hasG3 := n.probes["g3"]
		n.mu.Unlock()
		if hasG1 || hasG2 || !hasG3 || !p3.failingSince.IsZero() {
			t.Fatalf("empty round should clear failures and keep healthy g3: g1=%v g2=%v g3=%v", hasG1, hasG2, hasG3)
		}

		// Advance past probeFresh so old healthy g3 expires cleanly.
		time.Sleep(probeFresh)
		n.confirm(time.Now(), leaseSeconds)
		if !n.eligible() {
			t.Fatal("expired healthy observer must not trigger retirement")
		}

		// g1/g2 fail for 10s, then g2 disconnects for one round -> streak resets, must not retire at 12s.
		for step := range 6 {
			rows := []*mvccpb.KeyValue{probeRow("g1", "peer", 1)}
			if step != 4 {
				rows = append(rows, probeRow("g2", "peer", 2))
			}
			r := probeRound{prefix: testProbePrefix, sent: time.Now(), revision: 1}
			r.consume(n, rows, leases)
			n.confirm(time.Now(), leaseSeconds)
			if !n.eligible() {
				t.Fatalf("step %d: retired despite g2 disconnect resetting streak", step)
			}
			if step < 5 {
				time.Sleep(2 * time.Second)
			}
		}

		// Single-vote Observe API and startProbes nil-clear path remain intact.
		Observe(n, "g1", false)
		Observe(n, "g3", true)
		n.clearProbeFailures(nil)
		n.mu.Lock()
		_, hasG1AfterClear := n.probes["g1"]
		_, hasG3AfterClear := n.probes["g3"]
		n.mu.Unlock()
		if hasG1AfterClear || !hasG3AfterClear {
			t.Fatalf("clearProbeFailures(nil) should clear failing g1 and keep healthy g3: g1=%v g3=%v", hasG1AfterClear, hasG3AfterClear)
		}
	})
}
