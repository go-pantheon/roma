package admission

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/ownership"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

const (
	probeLimit      = 2 * time.Second
	registrationTTL = 15
)

type registrar struct {
	gate      *Gate
	check     Probe
	client    *clientv3.Client
	leases    pb.LeaseClient
	ctx       context.Context
	cancel    context.CancelFunc
	watch     sync.WaitGroup
	mu        sync.Mutex
	lease     clientv3.LeaseID
	revokeErr error
	closed    bool
	cluster   uint64
	value     string
}

func newRegistrar(client *clientv3.Client, g *Gate, check Probe) *registrar {
	ctx, cancel := context.WithCancel(client.Ctx())
	return &registrar{gate: g, check: check, client: client, ctx: ctx, cancel: cancel,
		leases: pb.NewLeaseClient(client.ActiveConnection())}
}

func NewRegistrar(client *clientv3.Client, g *Gate, check Probe) (registry.Registrar, func(), error) {
	stop, err := g.serve(controlDir)
	if err != nil {
		return nil, nil, err
	}
	r := newRegistrar(client, g, check)
	return r, func() {
		if err := r.close(context.Background(), ""); err != nil {
			slog.Warn("registration revoke unconfirmed, waiting for expiry")
		}
		stop()
	}, nil
}

func (g *Gate) dependencies(ctx context.Context, check Probe) error {
	err := check(ctx)
	if errors.Is(err, errCollectionChanged) {
		g.fail(err)
		g.node.Retire()
	}
	return err
}

func (g *Gate) eligible(ctx context.Context, check Probe) error {
	if err := g.dependencies(ctx, check); err != nil {
		return err
	}
	ok, err := g.node.Alive(ctx, g.node.BootID())
	if err != nil {
		return err
	}
	if !ok || !g.node.Valid() {
		return ownership.ErrFenced
	}
	return ctx.Err()
}

// Refresh is for standalone nodes. Deployed nodes need the registrar's proof.
func (g *Gate) Refresh(ctx context.Context, check Probe) {
	if ownership.HasSlot(g.node) {
		return
	}
	start := time.Now()
	read, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	g.refresh(g.eligible(read, check) == nil, start)
}

func validEndpoints(endpoints []string) bool {
	if len(endpoints) != 3 {
		return false
	}
	u, err := url.Parse(endpoints[0])
	if err != nil {
		return false
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); !ip.IsGlobalUnicast() && !ip.IsLoopback() {
		return false
	}
	return slices.Contains(endpoints, "http://"+net.JoinHostPort(host, "8000")) &&
		slices.Contains(endpoints, "http://"+net.JoinHostPort(host, "8100")) &&
		slices.Contains(endpoints, "grpc://"+net.JoinHostPort(host, "9100"))
}

func validInstance(s *registry.ServiceInstance, id string) bool {
	if s == nil || len(id) != 26 || s.ID != id || s.Version == "" || !validEndpoints(s.Endpoints) {
		return false
	}
	md := s.Metadata
	if md["pantheon.boot"] != id || md["svc"] != s.Name || md["ver"] != s.Version {
		return false
	}
	switch s.Name {
	case "roma.player.service":
		return len(md) == 6
	case "roma.room.service":
		index, e1 := strconv.ParseUint(md["pantheon.shard"], 10, 31)
		count, e2 := strconv.ParseUint(md["pantheon.shards"], 10, 31)
		return len(md) == 8 && e1 == nil && e2 == nil && index < count &&
			strconv.FormatUint(index, 10) == md["pantheon.shard"] && strconv.FormatUint(count, 10) == md["pantheon.shards"]
	default:
		return false
	}
}

func unchanged(key, value string, lease clientv3.LeaseID, revision int64) []clientv3.Cmp {
	return []clientv3.Cmp{
		clientv3.Compare(clientv3.Value(key), "=", value),
		clientv3.Compare(clientv3.LeaseValue(key), "=", lease),
		clientv3.Compare(clientv3.Version(key), "=", 1),
		clientv3.Compare(clientv3.CreateRevision(key), "=", revision),
		clientv3.Compare(clientv3.ModRevision(key), "=", revision),
	}
}

// Kratos binds the three endpoints before Register. Publish only once and never
// retry an ambiguous commit. The controller alone can clear pending.
func (r *registrar) Register(ctx context.Context, s *registry.ServiceInstance) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.value != "" || r.ctx.Err() != nil {
		return errUnavailable
	}
	node := r.gate.node
	defer func() {
		if err != nil {
			r.cancel()
			node.Retire()
			err = errors.Join(err, r.revoke(context.Background()))
		}
	}()
	if !validInstance(s, node.BootID()) || r.gate.Status().State != "starting" {
		return errUnavailable
	}
	boot, err := ownership.RegistrationFor(node, s.Metadata["profile"], s.Name, s.Metadata["color"], s.Metadata["node"])
	if err != nil {
		return err
	}
	value, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err = r.gate.eligible(ctx, r.check); err != nil {
		return err
	}
	if err = r.checkBootLease(ctx, boot.Lease, boot.Cluster); err != nil {
		return err
	}
	start := time.Now()
	grant, err := r.client.Grant(ctx, registrationTTL)
	if err != nil {
		return err
	}
	if grant == nil || grant.ID == 0 || grant.ID == boot.Lease || grant.GetClusterId() != boot.Cluster {
		return ownership.ErrFenced
	}
	r.lease, r.cluster, r.value = grant.ID, boot.Cluster, string(value)
	if grant.Error != "" || grant.TTL <= int64(freshness/time.Second) || !node.Valid() {
		return ownership.ErrFenced
	}
	key := "/microservices/" + s.Name + "/" + s.ID
	proof := unchanged(boot.Key, s.ID, boot.Lease, boot.Revision)
	free := append(slices.Clone(proof), clientv3.Compare(clientv3.Version(key), "=", 0),
		clientv3.Compare(clientv3.Version(boot.SlotKey), "=", 0), clientv3.Compare(clientv3.Version(boot.PendingKey), "=", 0))
	tx, err := r.client.Txn(ctx).If(free...).Then(
		clientv3.OpPut(key, r.value, clientv3.WithLease(r.lease)),
		clientv3.OpPut(boot.SlotKey, s.ID, clientv3.WithLease(r.lease)),
		clientv3.OpPut(boot.PendingKey, s.ID),
	).Commit()
	if err != nil {
		return err
	}
	if tx == nil || !tx.Succeeded || tx.Header.GetClusterId() != boot.Cluster || tx.Header.GetRevision() <= boot.Revision ||
		ctx.Err() != nil || r.ctx.Err() != nil || !node.Valid() {
		return ownership.ErrFenced
	}
	revision := tx.Header.Revision
	proof = append(proof, unchanged(key, r.value, r.lease, revision)...)
	proof = append(proof, unchanged(boot.SlotKey, s.ID, r.lease, revision)...)
	proof = append(proof, unchanged(boot.PendingKey, s.ID, 0, revision)...)
	deadline := start.Add(time.Duration(min(grant.TTL, registrationTTL)) * time.Second)
	r.watch.Go(func() { r.monitor(boot.Lease, proof, deadline) })
	return nil
}

func (r *registrar) monitor(boot clientv3.LeaseID, proof []clientv3.Cmp, deadline time.Time) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for r.gate.node.Valid() {
		if r.ctx.Err() != nil {
			return
		}
		start := time.Now()
		read, cancel := context.WithTimeout(r.ctx, probeLimit)
		err := r.verify(read, boot, proof, &deadline)
		cancel()
		// A completed negative comparison survives cancellation by close.
		if errors.Is(err, ownership.ErrFenced) || errors.Is(err, rpctypes.ErrLeaseNotFound) ||
			!time.Now().Before(deadline) || !r.gate.node.Valid() {
			break
		}
		if r.ctx.Err() != nil {
			return
		}
		if err != nil {
			r.gate.refresh(false, start)
		}
		read, cancel = context.WithTimeout(r.ctx, probeLimit)
		ok := r.gate.dependencies(read, r.check) == nil && read.Err() == nil
		cancel()
		r.gate.refresh(ok && err == nil, start)
		if !r.gate.node.Valid() {
			break
		}
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
		}
	}
	r.gate.fail(ownership.ErrFenced)
	r.gate.node.Retire()
	if r.ctx.Err() == nil {
		if err := r.revoke(context.Background()); err != nil {
			slog.Warn("retired registration revoke unconfirmed, waiting for expiry")
		}
	}
}

func (r *registrar) checkBootLease(ctx context.Context, lease clientv3.LeaseID, cluster uint64) error {
	ttl, err := r.client.TimeToLive(ctx, lease)
	if err != nil {
		return err
	}
	if ttl == nil || ttl.ID != lease || ttl.GetClusterId() != cluster || ttl.TTL < 0 {
		return ownership.ErrFenced
	}
	if ttl.TTL <= int64(freshness/time.Second) {
		return errUnavailable
	}
	return nil
}

func (r *registrar) verify(ctx context.Context, boot clientv3.LeaseID, proof []clientv3.Cmp, deadline *time.Time) error {
	sent := time.Now()
	renewed, err := r.client.KeepAliveOnce(ctx, r.lease)
	if err != nil {
		return err
	}
	if renewed == nil || renewed.ID != r.lease || renewed.GetClusterId() != r.cluster ||
		renewed.TTL <= 0 || !time.Now().Before(*deadline) {
		return ownership.ErrFenced
	}
	*deadline = sent.Add(time.Duration(min(renewed.TTL, registrationTTL)) * time.Second)
	if err := r.checkBootLease(ctx, boot, r.cluster); err != nil {
		return err
	}
	tx, err := r.client.Txn(ctx).If(proof...).Commit()
	if err != nil {
		return err
	}
	if tx == nil || !tx.Succeeded || tx.Header.GetClusterId() != r.cluster {
		return ownership.ErrFenced
	}
	if renewed.TTL <= int64(freshness/time.Second) {
		return errUnavailable
	}
	return ctx.Err()
}

// Revoke by the originally granted lease, never by name. A replacement under
// another lease and the unleased pending record must survive cleanup.
func (r *registrar) revoke(parent context.Context) error {
	if r.lease == 0 || r.revokeErr != nil {
		return r.revokeErr
	}
	ctx, cancel := context.WithTimeout(parent, probeLimit)
	defer cancel()
	// clientv3.Lease marks Revoke repeatable. Use the same connection directly
	// and end the interceptor's retry budget when the first RPC finishes.
	resp, err := r.leases.LeaseRevoke(ctx, &pb.LeaseRevokeRequest{ID: int64(r.lease)},
		grpc.OnFinish(func(error) { cancel() }))
	err = rpctypes.Error(err)
	switch {
	case errors.Is(err, rpctypes.ErrLeaseNotFound):
		err = errors.Join(ownership.ErrFenced, err)
	case err == nil && (resp == nil || resp.Header.GetClusterId() != r.cluster):
		err = ownership.ErrFenced
	case err == nil:
		r.lease = 0
		return nil
	}
	r.revokeErr = err
	g := r.gate
	g.mu.Lock()
	g.failure = errors.Join(g.failure, err)
	g.status.State = "failed"
	g.mu.Unlock()
	if errors.Is(err, ownership.ErrFenced) {
		g.node.Retire()
	}
	return err
}

func (r *registrar) close(ctx context.Context, expected string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if expected != "" && expected != r.value {
		return errUnavailable
	}
	// Kratos retries Stop on retirement and only cancels transports after a
	// nil Deregister. AfterStop still returns Gate.Err on this local-only retry.
	if r.closed {
		return nil
	}
	r.closed = true
	r.gate.BeginDrain()
	r.cancel()
	r.watch.Wait()
	err := r.revoke(ctx)
	if expected == "" {
		return err
	}
	return r.gate.Err()
}

func (r *registrar) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	value, err := json.Marshal(s)
	if err != nil {
		return errUnavailable
	}
	return r.close(ctx, string(value))
}
