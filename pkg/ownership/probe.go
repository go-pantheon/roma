package ownership

import (
	"context"
	"crypto/rand"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Keep this loop independent of lease renewal. A registry outage may suspend
// observation, but must not delay a renewal or hold the boot's mutex.
func (n *boot) startProbes(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		var round probeRound
		last := time.Now()
		for ctx.Err() == nil {
			if round.rotate(ctx, n) {
				last = time.Now()
			} else {
				n.clearProbeFailures(nil)
			}
			if time.Since(last) >= stallLimit {
				slog.Warn("no fresh gateway probes, probe eviction suspended", "boot", n.id)
				last = time.Now()
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

type probeRound struct {
	prefix   string
	sent     time.Time
	revision int64
}

// Rotate and collect in a single etcd transaction. A lost response discards
// that round. Only a new challenge can establish a new local time bound.
func (r *probeRound) rotate(parent context.Context, n *boot) bool {
	if !n.Valid() {
		*r = probeRound{}
		return false
	}
	if n.slot != "" && !n.sameTarget(n.client) {
		n.lose()
		*r = probeRound{}
		return false
	}
	ctx, cancel := context.WithTimeout(parent, rpcLimit)
	defer cancel()
	scope := strings.TrimPrefix(n.prefix, "/pantheon/boots/")
	path := scope + n.id
	observers := "/pantheon/observers/" + scope
	nonce := rand.Text()
	sent := time.Now()
	ops := []clientv3.Op{clientv3.OpPut("/pantheon/challenges/"+path, nonce, clientv3.WithLease(n.lease))}
	if r.prefix != "" {
		ops = append(ops, clientv3.OpGet(r.prefix, clientv3.WithPrefix(), clientv3.WithLimit(256)),
			clientv3.OpGet(observers, clientv3.WithPrefix(), clientv3.WithLimit(2048)))
	}
	tx, err := n.client.Txn(ctx).If(clientv3.Compare(clientv3.LeaseValue(n.prefix+n.id), "=", n.lease)).
		Then(ops...).Commit()
	if n.slot != "" && !n.sameTarget(n.client) {
		n.lose()
		*r = probeRound{}
		return false
	}
	if err != nil || tx == nil || !tx.Succeeded || ctx.Err() != nil {
		*r = probeRound{}
		return false
	}
	if tx.Header.GetClusterId() != n.cluster {
		n.lose()
		*r = probeRound{}
		return false
	}
	ok := false
	if len(tx.Responses) == 3 {
		rows, sources := tx.Responses[1].GetResponseRange(), tx.Responses[2].GetResponseRange()
		if rows != nil && sources != nil && !rows.More && !sources.More {
			ok = r.consume(n, rows.Kvs, observerLeases(observers, sources.Kvs))
		}
	}
	*r = probeRound{prefix: "/pantheon/probes/" + path + "/" + nonce + "/", sent: sent, revision: tx.Header.Revision}
	return ok
}

// Grant Janus write access only to its own observer prefix. A report must
// share its lease with a live registration in the same domain and snapshot.
func observerLeases(prefix string, rows []*mvccpb.KeyValue) map[int64]string {
	leases := make(map[int64]string, len(rows))
	for _, row := range rows {
		path, ok := strings.CutPrefix(string(row.Key), prefix)
		source, id, _ := strings.Cut(path, "/")
		if !ok || !segment(source) || row.Lease == 0 || id != strconv.FormatInt(row.Lease, 10) || string(row.Value) != "janus.gate.interface" {
			continue
		}
		if _, duplicate := leases[row.Lease]; duplicate {
			source = ""
		}
		leases[row.Lease] = source
	}
	return leases
}

func (r *probeRound) consume(n *boot, rows []*mvccpb.KeyValue, leases map[int64]string) bool {
	if r.prefix == "" || time.Since(r.sent) >= probeFresh {
		return false
	}
	defer func() { *r = probeRound{} }()
	votes := make(map[string]bool, len(rows))
	for _, row := range rows {
		source, ok := strings.CutPrefix(string(row.Key), r.prefix)
		if !ok || !segment(source) || row.ModRevision <= r.revision || leases[row.Lease] != source || !segment(string(row.Value)) {
			continue
		}
		votes[source] = votes[source] || string(row.Value) == n.id
	}
	// Clear absent failures and apply the whole round under one lock so
	// eligible() never observes a half-applied round.
	n.applyProbeVotes(votes)
	return len(votes) != 0
}

func (n *boot) clearProbeFailures(votes map[string]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.retired {
		return
	}
	n.clearProbeFailuresLocked(votes)
}
