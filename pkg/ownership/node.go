package ownership

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	leaseSeconds  = 15
	margin        = 3 * time.Second
	rpcLimit      = 2 * time.Second
	renewInterval = 3 * time.Second
	probeFresh    = 5 * time.Second
	stallLimit    = 12 * time.Second
)

type boot struct {
	client     *clientv3.Client
	id, prefix string
	lease      clientv3.LeaseID
	cluster    uint64
	slot       string
	revision   int64
	cancel     context.CancelFunc

	mu                       sync.Mutex
	sent, deadline, progress time.Time
	retired                  bool
	probes                   map[string]observation
}

type observation struct{ at, failingSince time.Time }

func segment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\x00")
}

// Start registers once. Cleanup retires before attempting a bounded revoke.
// The caller owns the client and must keep it open until cleanup returns.
func Start(c *clientv3.Client, profile, service, color string) (Node, func(), error) {
	return start(c, profile, service, color, "")
}

// StartForSlot checks the deployment fence in the boot creation transaction.
// Standalone ownership users have no discovery slot and continue to use Start.
func StartForSlot(c *clientv3.Client, profile, service, color, slot string) (Node, func(), error) {
	if !segment(slot) || strings.TrimSpace(slot) != slot {
		return nil, nil, ErrFenced
	}
	return start(c, profile, service, color, slot)
}

// BootRecord pins the independent ownership lease for atomic service publication.
type BootRecord struct {
	Key, SlotKey, PendingKey string
	Lease                    clientv3.LeaseID
	Cluster                  uint64
	Revision                 int64
}

func slotKeys(slot string) (string, string) {
	return "/pantheon-local/slots/" + slot, "/pantheon-local/pending/" + slot
}

func HasSlot(node Node) bool {
	n, ok := node.(*boot)
	return ok && n.slot != ""
}

func RegistrationFor(node Node, profile, service, color, slot string) (BootRecord, error) {
	n, ok := node.(*boot)
	if !ok || n.slot == "" || n.slot != slot || n.prefix != "/pantheon/boots/"+profile+"/"+service+"/"+color+"/" || !n.Valid() {
		return BootRecord{}, ErrFenced
	}
	key, pending := slotKeys(slot)
	return BootRecord{Key: n.prefix + n.id, SlotKey: key, PendingKey: pending,
		Lease: n.lease, Cluster: n.cluster, Revision: n.revision}, nil
}

func start(c *clientv3.Client, profile, service, color, slot string) (Node, func(), error) {
	if c == nil || !segment(profile) || !segment(service) || !segment(color) {
		return nil, nil, errors.New("invalid boot registry")
	}
	ctx, stop := context.WithTimeout(c.Ctx(), 2*rpcLimit)
	defer stop()
	sent := time.Now()
	grant, err := c.Grant(ctx, leaseSeconds)
	if err != nil {
		return nil, nil, err
	}
	if grant == nil || grant.ID == 0 {
		return nil, nil, ErrFenced
	}
	run, cancel := context.WithCancel(c.Ctx())
	n := &boot{client: c, id: rand.Text(), prefix: "/pantheon/boots/" + profile + "/" + service + "/" + color + "/",
		lease: grant.ID, cluster: grant.GetClusterId(), slot: slot, cancel: cancel, sent: sent, deadline: expiry(sent, grant.TTL)}
	if grant.Error != "" || !n.Valid() || (slot != "" && n.cluster == 0) {
		n.Retire()
		n.revoke()
		return nil, nil, ErrFenced
	}
	key := n.prefix + n.id
	free := []clientv3.Cmp{clientv3.Compare(clientv3.Version(key), "=", 0)}
	if slot != "" {
		active, pending := slotKeys(slot)
		free = append(free, clientv3.Compare(clientv3.Version(active), "=", 0), clientv3.Compare(clientv3.Version(pending), "=", 0))
	}
	tx, err := c.Txn(ctx).If(free...).
		Then(clientv3.OpPut(key, n.id, clientv3.WithLease(n.lease))).Commit()
	if err != nil || tx == nil || !tx.Succeeded || tx.Header.GetClusterId() != n.cluster ||
		(slot != "" && tx.Header.GetRevision() <= 0) || !n.Valid() {
		n.Retire()
		n.revoke()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, ErrFenced
	}
	n.revision = tx.Header.GetRevision()
	stopProbes := n.startProbes(run)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer n.revoke()
		defer stopProbes()
		defer n.Retire()
		n.renew(run)
	}()
	return n, func() { n.Retire(); <-done }, nil
}

func expiry(sent time.Time, ttl int64) time.Time {
	return sent.Add(time.Duration(min(ttl, leaseSeconds))*time.Second - margin)
}

func (n *boot) BootID() string { return n.id }

func (n *boot) Valid() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.valid(time.Now())
}

func (n *boot) valid(now time.Time) bool {
	if !now.Before(n.deadline) || (!n.progress.IsZero() && now.Sub(n.progress) >= stallLimit) {
		n.retire()
	}
	return !n.retired
}

func (n *boot) Retire() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.retire()
}

func (n *boot) retire() {
	if !n.retired {
		n.retired = true
		n.cancel()
	}
}

func (n *boot) revoke() {
	ctx, cancel := context.WithTimeout(context.Background(), rpcLimit)
	defer cancel()
	if _, err := n.client.Revoke(ctx, n.lease); err != nil {
		slog.Warn("boot revoke unconfirmed, waiting for expiry", "boot", n.id)
	}
}

func (n *boot) Alive(ctx context.Context, id string) (bool, error) {
	if !segment(id) || !n.Valid() {
		return false, ErrFenced
	}
	ctx, cancel := context.WithTimeout(ctx, rpcLimit)
	defer cancel()
	// Default Get is linearizable. Never use a watch cache to declare absence.
	r, err := n.client.Get(ctx, n.prefix+id)
	if err != nil {
		return false, err
	}
	if r == nil || r.Header.GetClusterId() != n.cluster || !n.Valid() {
		n.Retire()
		return false, ErrFenced
	}
	if id == n.id && (len(r.Kvs) != 1 || r.Kvs[0].GetLease() != int64(n.lease) ||
		n.slot != "" && (string(r.Kvs[0].Key) != n.prefix+n.id || string(r.Kvs[0].Value) != n.id ||
			r.Kvs[0].CreateRevision != n.revision || r.Kvs[0].ModRevision != n.revision)) {
		n.Retire()
		return false, ErrFenced
	}
	return len(r.Kvs) != 0, nil
}

func (n *boot) renew(ctx context.Context) {
	ticker := time.NewTicker(renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !n.eligible() {
				return
			}
			rpc, cancel := context.WithTimeout(ctx, rpcLimit)
			sent := time.Now()
			r, err := n.client.KeepAliveOnce(rpc, n.lease)
			cancel()
			if errors.Is(err, rpctypes.ErrLeaseNotFound) {
				return
			}
			if err != nil {
				continue
			}
			if r == nil || r.GetClusterId() != n.cluster || r.ID != n.lease {
				return
			}
			n.confirm(sent, r.TTL)
		}
	}
}

func (n *boot) confirm(sent time.Time, ttl int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	if !n.valid(now) || !sent.After(n.sent) {
		return
	}
	n.sent, n.deadline = sent, expiry(sent, ttl)
	n.valid(now)
}

// Progress arms the watchdog on first call. Tick through the business queue
// even when idle. A separate timer that bypasses the queue would mask stalls.
func Progress(node Node) {
	if n, ok := node.(*boot); ok {
		n.mu.Lock()
		defer n.mu.Unlock()
		now := time.Now()
		if n.valid(now) {
			n.progress = now
		}
	}
}

// Observe accepts challenge outcomes from trusted, independently healthy
// gateways. Stop submitting samples when the observer itself is unavailable.
func Observe(node Node, source string, healthy bool) {
	n, ok := node.(*boot)
	if !ok || source == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.retired {
		return
	}
	if n.probes == nil {
		n.probes = make(map[string]observation)
	}
	now := time.Now()
	p := n.probes[source]
	if healthy {
		p.failingSince = time.Time{}
	} else if p.failingSince.IsZero() || now.Sub(p.at) > probeFresh {
		p.failingSince = now
	}
	p.at = now
	n.probes[source] = p
}

func (n *boot) eligible() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	failures := 0
	observed := len(n.probes) > 0
	for source, p := range n.probes {
		if now.Sub(p.at) > probeFresh {
			delete(n.probes, source)
			continue
		}
		if !p.failingSince.IsZero() && now.Sub(p.failingSince) >= stallLimit {
			failures++
		}
	}
	if observed && len(n.probes) == 0 {
		slog.Warn("boot probes stale, suspending probe eviction", "boot", n.id)
	}
	if failures >= 2 && failures == len(n.probes) {
		n.retire()
	}
	return n.valid(now)
}
