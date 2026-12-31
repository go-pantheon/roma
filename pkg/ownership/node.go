package ownership

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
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
	client        *clientv3.Client
	conn          *grpc.ClientConn
	id, prefix    string
	lease         clientv3.LeaseID
	cluster       uint64
	slot          string
	endpoints     []string
	done          chan struct{}
	shutdownUntil time.Time
	lost          bool
	revision      int64
	cancel        context.CancelFunc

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

// ErrSlotOccupied reports that StartForSlot failed its creation transaction
// because the active or pending slot key was present while the boot key was absent.
var ErrSlotOccupied = fmt.Errorf("%w: slot occupied", ErrFenced)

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
	owner                    *boot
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
	return BootRecord{owner: n, Key: n.prefix + n.id, SlotKey: key, PendingKey: pending,
		Lease: n.lease, Cluster: n.cluster, Revision: n.revision}, nil
}

func prepareRegistry(c *clientv3.Client, conn *grpc.ClientConn, eps []string, slot string) (uint64, error) {
	if conn == nil {
		return 0, nil
	}
	plan, bound := lookupRegistryConfig(c)
	if !bound {
		if slot != "" && (len(eps) != 1 || strings.TrimSpace(eps[0]) == "") {
			return 0, ErrFenced
		}
		return 0, nil
	}
	if !slices.Equal(eps, plan.Endpoints) {
		return 0, ErrFenced
	}
	if !plan.HasClusterID {
		return 0, nil
	}
	if err := preflightCluster(c, plan); err != nil {
		return 0, err
	}
	if !slices.Equal(c.Endpoints(), plan.Endpoints) || c.ActiveConnection() != conn {
		return 0, ErrFenced
	}
	return plan.ClusterID, nil
}

func start(c *clientv3.Client, profile, service, color, slot string) (Node, func(), error) {
	if c == nil || !segment(profile) || !segment(service) || !segment(color) {
		return nil, nil, errors.New("invalid boot registry")
	}
	eps := slices.Clone(c.Endpoints())
	conn := c.ActiveConnection()
	expectedCluster, err := prepareRegistry(c, conn, eps, slot)
	if err != nil {
		return nil, nil, err
	}
	ctx, stop := context.WithTimeout(c.Ctx(), 2*rpcLimit)
	defer stop()
	sent := time.Now()
	grant, err := c.Grant(ctx, leaseSeconds)
	if err != nil {
		return nil, nil, err
	}
	if grant == nil || grant.ID == 0 || (expectedCluster != 0 && grant.GetClusterId() != expectedCluster) {
		return nil, nil, ErrFenced
	}
	if conn != nil && (!slices.Equal(c.Endpoints(), eps) || c.ActiveConnection() != conn) {
		return nil, nil, ErrFenced
	}
	run, cancel := context.WithCancel(c.Ctx())
	n := &boot{client: c, conn: conn, endpoints: eps, done: make(chan struct{}), id: rand.Text(), prefix: "/pantheon/boots/" + profile + "/" + service + "/" + color + "/",
		lease: grant.ID, cluster: grant.GetClusterId(), slot: slot, cancel: cancel, sent: sent, deadline: expiry(sent, grant.TTL)}
	if err := n.create(ctx, grant); err != nil {
		n.Retire()
		if slot == "" {
			n.revoke()
		}
		return nil, nil, err
	}
	stopProbes := n.startProbes(run)
	go func() {
		defer close(n.done)
		if slot == "" {
			defer n.revoke()
		}
		defer stopProbes()
		defer n.Retire()
		n.renew(run)
	}()
	return n, n.cleanup, nil
}

func (n *boot) create(ctx context.Context, grant *clientv3.LeaseGrantResponse) error {
	c := n.client
	if grant.Error != "" || !n.Valid() || (n.slot != "" && (n.cluster == 0 || !n.sameTarget(c))) {
		return ErrFenced
	}
	key := n.prefix + n.id
	free := []clientv3.Cmp{clientv3.Compare(clientv3.Version(key), "=", 0)}
	var active, pending string
	if n.slot != "" {
		active, pending = slotKeys(n.slot)
		free = append(free, clientv3.Compare(clientv3.Version(active), "=", 0), clientv3.Compare(clientv3.Version(pending), "=", 0))
	}
	txn := c.Txn(ctx).If(free...).Then(clientv3.OpPut(key, n.id, clientv3.WithLease(n.lease)))
	if n.slot != "" {
		txn = txn.Else(
			clientv3.OpGet(key, clientv3.WithCountOnly()),
			clientv3.OpGet(active, clientv3.WithCountOnly()),
			clientv3.OpGet(pending, clientv3.WithCountOnly()),
		)
	}
	tx, err := txn.Commit()
	if err != nil {
		return err
	}
	if tx == nil || tx.Header.GetClusterId() != n.cluster || (n.slot != "" && !n.sameTarget(c)) {
		return ErrFenced
	}
	if !tx.Succeeded && n.slot != "" {
		return n.rejectSlotCreate(ctx, tx, grant.GetRevision())
	}
	if !tx.Succeeded || (n.slot != "" && (tx.Header.GetRevision() <= 0 || !ValidPuts(tx, 1))) || !n.Valid() {
		return ErrFenced
	}
	n.revision = tx.Header.GetRevision()
	return nil
}

func (n *boot) rejectSlotCreate(ctx context.Context, tx *clientv3.TxnResponse, grantRevision int64) error {
	if !n.Valid() {
		return ErrFenced
	}
	occupied, ok := slotConflictReceipt(tx, grantRevision)
	if !ok {
		return ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrFenced, err)
	}
	// Revoke has its own deadline. Startup may expire while it completes.
	if err := n.revokeLease(n.lease); err != nil {
		return errors.Join(ErrFenced, err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrFenced, err)
	}
	if occupied {
		return ErrSlotOccupied
	}
	return ErrFenced
}

func (n *boot) cleanup() {
	// Only an unpublished, still live boot can be released by Wire.
	if n.slot != "" && n.Valid() {
		if err := ReleaseBoot(n); err != nil {
			slog.Warn("unpublished boot release unconfirmed")
		}
	}
	StopBoot(n)
}

func (n *boot) sameTarget(c *clientv3.Client) bool {
	return c == n.client && slices.Equal(c.Endpoints(), n.endpoints) && c.ActiveConnection() == n.conn
}

func (b BootRecord) BoundTo(c *clientv3.Client) bool {
	return b.owner != nil && b.owner.sameTarget(c)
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
	if n.conn != nil && n.slot != "" && !n.sameTarget(n.client) {
		n.lost = true
		n.retire()
		return false
	}
	if !now.Before(n.deadline) || (!now.Before(n.shutdownUntil) && !n.progress.IsZero() && now.Sub(n.progress) >= stallLimit) {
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

func (n *boot) selfDrifted(c *clientv3.Client, id string) bool {
	if n.slot != "" && id == n.id && !n.sameTarget(c) {
		n.lose()
		return true
	}
	return false
}

func (n *boot) Alive(ctx context.Context, id string) (bool, error) {
	if !segment(id) || !n.Valid() {
		return false, ErrFenced
	}
	ctx, cancel := context.WithTimeout(ctx, rpcLimit)
	defer cancel()
	// Default Get is linearizable. Never use a watch cache to declare absence.
	c := n.client
	if n.selfDrifted(c, id) {
		return false, ErrFenced
	}
	r, err := c.Get(ctx, n.prefix+id)
	if n.selfDrifted(c, id) {
		return false, ErrFenced
	}
	if err != nil {
		return false, err
	}
	if r == nil || r.Header.GetClusterId() != n.cluster || !n.Valid() {
		n.Retire()
		return false, ErrFenced
	}
	if n.slot != "" && !n.sameTarget(c) {
		return false, ErrFenced
	}
	if n.slot != "" && id != n.id && len(r.Kvs) == 0 {
		// Only a complete, current absence permits takeover.
		rev := r.Header.GetRevision()
		if r.Count != 0 || r.More || rev <= 0 || rev < n.revision || !n.sameTarget(c) {
			return false, ErrFenced
		}
		return false, ctx.Err()
	}
	if id == n.id && (len(r.Kvs) != 1 || r.Kvs[0].GetLease() != int64(n.lease) ||
		n.slot != "" && (string(r.Kvs[0].Key) != n.prefix+n.id || string(r.Kvs[0].Value) != n.id ||
			r.Kvs[0].Version != 1 || r.Kvs[0].CreateRevision != n.revision || r.Kvs[0].ModRevision != n.revision)) {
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
			if n.slot != "" && !n.sameTarget(n.client) {
				n.lose()
				return
			}
			rpc, cancel := context.WithTimeout(ctx, rpcLimit)
			sent := time.Now()
			r, err := n.client.KeepAliveOnce(rpc, n.lease)
			cancel()
			if n.slot != "" && !n.sameTarget(n.client) {
				n.lose()
				return
			}
			if errors.Is(err, rpctypes.ErrLeaseNotFound) {
				n.lose()
				return
			}
			if err != nil {
				continue
			}
			if r == nil || r.GetClusterId() != n.cluster || r.ID != n.lease || r.TTL <= 0 || (n.slot != "" && !n.sameTarget(n.client)) {
				n.lose()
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
	ProgressAt(node, time.Now())
}

// ProgressAt arms or updates the watchdog to the observed progress timestamp.
// A zero timestamp is ignored so callers without a sample do not reset it.
func ProgressAt(node Node, at time.Time) {
	if at.IsZero() {
		return
	}
	if n, ok := node.(*boot); ok {
		n.mu.Lock()
		defer n.mu.Unlock()
		now := time.Now()
		if n.valid(now) {
			n.progress = at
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
	n.observeLocked(source, healthy, time.Now())
}

func (n *boot) observeLocked(source string, healthy bool, now time.Time) {
	if n.retired || source == "" {
		return
	}
	if n.probes == nil {
		n.probes = make(map[string]observation)
	}
	p := n.probes[source]
	if healthy {
		p.failingSince = time.Time{}
	} else if p.failingSince.IsZero() || now.Sub(p.at) > probeFresh {
		p.failingSince = now
	}
	p.at = now
	n.probes[source] = p
}

func (n *boot) clearProbeFailuresLocked(votes map[string]bool) {
	for source, sample := range n.probes {
		if _, present := votes[source]; !present && !sample.failingSince.IsZero() {
			delete(n.probes, source)
		}
	}
}

func (n *boot) applyProbeVotes(votes map[string]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.retired {
		return
	}
	now := time.Now()
	n.clearProbeFailuresLocked(votes)
	for source, healthy := range votes {
		n.observeLocked(source, healthy, now)
	}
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
