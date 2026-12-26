package ownership

import (
	"testing"
	"testing/synctest"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
)

func TestProbeConsumption(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		now := time.Now()
		r := probeRound{prefix: "/reports/current/", sent: now, revision: 10}
		rows := []*mvccpb.KeyValue{
			{Key: []byte("/reports/current/g1"), Value: []byte("peer"), Lease: 1, ModRevision: 11},
			{Key: []byte("/reports/current/g2"), Value: []byte("peer"), Lease: 1, ModRevision: 11},
			{Key: []byte("/reports/current/g3"), Value: []byte("peer"), ModRevision: 12},
			{Key: []byte("/reports/old/g4"), Value: []byte("peer"), Lease: 4, ModRevision: 12},
			{Key: []byte("/reports/current/g5"), Value: []byte("peer"), Lease: 5, ModRevision: 10},
			{Key: []byte("/reports/current/g6/foo"), Value: []byte("peer"), Lease: 6, ModRevision: 13},
		}
		r.consume(n, rows, map[int64]string{1: "g1", 5: "g5", 6: "g6/foo"})
		if len(n.probes) != 1 {
			t.Fatalf("duplicate or stale observer counted: %v", n.probes)
		}
		time.Sleep(time.Second)
		r.consume(n, rows, map[int64]string{1: "g1", 5: "g5", 6: "g6/foo"})
		for _, p := range n.probes {
			if !p.at.Equal(now) {
				t.Fatal("consumed round was replayed")
			}
		}
		stale := probeRound{prefix: "/reports/current/", sent: now, revision: 10}
		time.Sleep(probeFresh)
		stale.consume(n, rows[:1], map[int64]string{1: "g1"})
		if !n.eligible() || len(n.probes) != 0 {
			t.Fatal("expired challenge revived old reports")
		}
	})
}

func TestProbeObserverLeaseBinding(t *testing.T) {
	t.Parallel()
	row := func(path string, lease int64) *mvccpb.KeyValue {
		return &mvccpb.KeyValue{Key: []byte(path), Lease: lease, Value: []byte("janus.gate.interface")}
	}
	leases := observerLeases("/env/", []*mvccpb.KeyValue{
		row("/env/g1/10", 10), row("/env/g2/10", 10), row("/env/g1/11", 11), row("/other/g2/12", 12),
		row("/env/g3/13", 14), row("/env/g4/0", 0), row("/env/g5/15", 15),
	})
	if leases[10] != "" || leases[11] != "g1" || leases[12] != "" || leases[14] != "" || leases[0] != "" || leases[15] != "g5" {
		t.Fatal("observer identity not scoped to a unique live lease", leases)
	}
}

func TestProbeQuorumBreak(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		n := testBoot(t)
		rows := []*mvccpb.KeyValue{
			{Key: []byte("/round/g1"), Value: []byte("ref"), Lease: 1, ModRevision: 2},
			{Key: []byte("/round/g2"), Value: []byte("ref"), Lease: 2, ModRevision: 2},
			{Key: []byte("/round/g3"), Value: []byte(n.id), Lease: 3, ModRevision: 2},
		}
		leases := map[int64]string{1: "g1", 2: "g2", 3: "g3"}
		for i := 0; i <= 13; i++ {
			r := probeRound{prefix: "/round/", sent: time.Now(), revision: 1}
			count := 2
			if i < 7 {
				count = 3
			}
			if i == 7 {
				count = 0
			}
			r.consume(n, rows[:count], leases)
			n.confirm(time.Now(), leaseSeconds)
			if !n.eligible() {
				t.Fatalf("retired after veto or observer outage in round %d", i)
			}
			time.Sleep(2 * time.Second)
		}
	})
}

func BenchmarkProbeRound(b *testing.B) {
	n := &boot{id: "target"}
	rows := []*mvccpb.KeyValue{
		{Key: []byte("/reports/g1"), Value: []byte("ref"), Lease: 1, ModRevision: 2},
		{Key: []byte("/reports/g2"), Value: []byte("ref"), Lease: 2, ModRevision: 2},
	}
	leases := map[int64]string{1: "g1", 2: "g2"}
	b.ReportAllocs()
	for b.Loop() {
		r := probeRound{prefix: "/reports/", sent: time.Now(), revision: 1}
		if !r.consume(n, rows, leases) {
			b.Fatal("no probes")
		}
	}
}
