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
)

const (
	probeLimit      = 2 * time.Second
	registrationTTL = 15
)

type registrar struct {
	gate     *Gate
	check    Probe
	client   *clientv3.Client
	kv       pb.KVClient
	ctx      context.Context
	cancel   context.CancelFunc
	watch    sync.WaitGroup
	mu       sync.Mutex
	lease    clientv3.LeaseID
	result   error
	boot     ownership.BootRecord
	key      string
	revision int64
	proof    []clientv3.Cmp
	deadline time.Time
	closed   bool
	value    string
}

func newRegistrar(client *clientv3.Client, g *Gate, check Probe) *registrar {
	ctx, cancel := context.WithCancel(client.Ctx())
	return &registrar{gate: g, check: check, client: client, ctx: ctx, cancel: cancel,
		kv: pb.NewKVClient(client.ActiveConnection())}
}

func NewRegistrar(client *clientv3.Client, g *Gate, check Probe) (registry.Registrar, func(), error) {
	return NewRegistrarInDir(client, g, check, controlDir)
}

func NewRegistrarInDir(client *clientv3.Client, g *Gate, check Probe, dir string) (registry.Registrar, func(), error) {
	stop, err := g.serve(dir)
	if err != nil {
		return nil, nil, err
	}
	r := newRegistrar(client, g, check)
	return r, func() {
		if err := r.close(""); err != nil {
			slog.Warn("registration retirement incomplete")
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
	case "roma.broadcaster.service":
		return len(md) == 6 && md["profile"] != "" && md["color"] != "" && md["node"] != ""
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
	unpublished := true
	defer func() {
		if err != nil {
			r.cancel()
			if unpublished && node.Valid() {
				err = errors.Join(err, r.rollback())
			}
			r.gate.fail(err)
			ownership.StopBoot(node)
			r.closed, r.result = true, err
		}
	}()
	if !validInstance(s, node.BootID()) || r.gate.Status().State != "starting" {
		return errUnavailable
	}
	boot, err := ownership.RegistrationFor(node, s.Metadata["profile"], s.Name, s.Metadata["color"], s.Metadata["node"])
	if err != nil {
		return err
	}
	if !boot.BoundTo(r.client) {
		unpublished = false
		return ownership.ErrFenced
	}
	r.boot = boot
	value, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err = r.gate.eligible(ctx, r.check); err != nil {
		return err
	}
	if err = r.checkLease(ctx, boot.Lease); err != nil {
		unpublished = errors.Is(err, errUnavailable)
		return err
	}
	start := time.Now()
	grant, err := r.client.Grant(ctx, registrationTTL)
	if err != nil {
		return err
	}
	if grant == nil || grant.ID == 0 || grant.ID == boot.Lease || grant.GetClusterId() != boot.Cluster || !boot.BoundTo(r.client) {
		unpublished = false
		return ownership.ErrFenced
	}
	r.lease, r.value = grant.ID, string(value)
	if grant.Error != "" || grant.TTL <= int64(freshness/time.Second) || !node.Valid() {
		return ownership.ErrFenced
	}
	r.deadline = start.Add(time.Duration(min(grant.TTL, registrationTTL)) * time.Second)
	unpublished, err = r.publish(ctx, s)
	return err
}

func (r *registrar) publish(ctx context.Context, s *registry.ServiceInstance) (unpublished bool, err error) {
	boot := r.boot
	key := "/microservices/" + s.Name + "/" + s.ID
	proof := unchanged(boot.Key, s.ID, boot.Lease, boot.Revision)
	free := append(slices.Clone(proof), clientv3.Compare(clientv3.Version(key), "=", 0),
		clientv3.Compare(clientv3.Version(boot.SlotKey), "=", 0), clientv3.Compare(clientv3.Version(boot.PendingKey), "=", 0))
	if !boot.BoundTo(r.client) || !r.gate.node.Valid() {
		return false, ownership.ErrFenced
	}
	tx, err := r.client.Txn(ctx).If(free...).Then(
		clientv3.OpPut(key, r.value, clientv3.WithLease(r.lease)),
		clientv3.OpPut(boot.SlotKey, s.ID, clientv3.WithLease(r.lease)),
		clientv3.OpPut(boot.PendingKey, s.ID),
	).Commit()
	if !boot.BoundTo(r.client) {
		return false, ownership.ErrFenced
	}
	if err != nil {
		return false, err
	}
	if tx == nil || tx.Header.GetClusterId() != boot.Cluster || tx.Header.GetRevision() < boot.Revision {
		return false, ownership.ErrFenced
	}
	if !tx.Succeeded {
		// No Else operations were requested. A nonempty reply is ambiguous.
		return len(tx.Responses) == 0, ownership.ErrFenced
	}
	if !ownership.ValidPuts(tx, 3) || tx.Header.Revision == boot.Revision ||
		ctx.Err() != nil || r.ctx.Err() != nil || !r.gate.node.Valid() {
		return false, ownership.ErrFenced
	}
	revision := tx.Header.Revision
	proof = append(proof, unchanged(key, r.value, r.lease, revision)...)
	proof = append(proof, unchanged(boot.SlotKey, s.ID, r.lease, revision)...)
	proof = append(proof, unchanged(boot.PendingKey, s.ID, 0, revision)...)
	r.key, r.revision, r.proof = key, revision, proof
	r.watch.Go(r.monitor)
	return false, nil
}

func (r *registrar) monitor() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for r.gate.node.Valid() {
		if r.ctx.Err() != nil {
			return
		}
		start := time.Now()
		read, cancel := context.WithTimeout(r.ctx, probeLimit)
		err := r.verify(read)
		cancel()
		// A completed negative comparison survives cancellation by close.
		if errors.Is(err, rpctypes.ErrLeaseNotFound) {
			r.gate.fail(errors.Join(ownership.ErrFenced, err))
			break
		}
		if errors.Is(err, ownership.ErrFenced) ||
			!time.Now().Before(r.deadline) || !r.gate.node.Valid() {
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
}

func (r *registrar) checkLease(ctx context.Context, lease clientv3.LeaseID) error {
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	ttl, err := r.client.TimeToLive(ctx, lease)
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	if err != nil {
		return err
	}
	if ttl == nil || ttl.ID != lease || ttl.GetClusterId() != r.boot.Cluster || ttl.TTL < 0 {
		return ownership.ErrFenced
	}
	if ttl.TTL <= int64(freshness/time.Second) {
		return errUnavailable
	}
	return nil
}

func (r *registrar) verify(ctx context.Context) error {
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	sent := time.Now()
	renewed, err := r.client.KeepAliveOnce(ctx, r.lease)
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	if err != nil {
		return err
	}
	if renewed == nil || renewed.ID != r.lease || renewed.GetClusterId() != r.boot.Cluster ||
		renewed.TTL <= 0 || !time.Now().Before(r.deadline) {
		return ownership.ErrFenced
	}
	r.deadline = sent.Add(time.Duration(min(renewed.TTL, registrationTTL)) * time.Second)
	if err := r.checkLease(ctx, r.boot.Lease); err != nil {
		return err
	}
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	tx, err := r.client.Txn(ctx).If(r.proof...).Commit()
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	if err != nil {
		return err
	}
	if tx == nil || !tx.Succeeded || len(tx.Responses) != 0 || tx.Header.GetClusterId() != r.boot.Cluster ||
		tx.Header.GetRevision() < r.revision {
		return ownership.ErrFenced
	}
	if renewed.TTL <= int64(freshness/time.Second) {
		return errUnavailable
	}
	return ctx.Err()
}

// A negative publication comparison is different from a lost commit reply.
// Only a confirmed unpublished registration can release an unused grant.
func (r *registrar) rollback() error {
	if r.lease != 0 {
		alive, err := r.gate.node.Alive(context.Background(), r.gate.node.BootID())
		if err != nil {
			return err
		}
		if !alive || !r.boot.BoundTo(r.client) {
			return ownership.ErrFenced
		}
		if err := r.boot.RevokeRegistration(r.lease); err != nil {
			return err
		}
	}
	return ownership.ReleaseBoot(r.gate.node)
}

func (r *registrar) close(expected string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if expected != "" && expected != r.value {
		return errUnavailable
	}
	if r.closed {
		return r.result
	}
	r.closed = true
	g := r.gate
	g.BeginDrain()
	r.cancel()
	r.watch.Wait()
	if expected == "" && r.value == "" {
		r.result = ownership.ReleaseBoot(g.node)
		return r.result
	}
	if g.Err() == nil {
		if expected == "" || g.Status().State != "drained" {
			g.fail(errUnavailable)
		} else if err := r.retire(); err != nil {
			g.fail(err)
		}
	}
	r.result = g.Err()
	if r.result != nil {
		ownership.StopBoot(g.node)
	}
	return r.result
}

func (r *registrar) Deregister(_ context.Context, s *registry.ServiceInstance) error {
	value, err := json.Marshal(s)
	if err != nil {
		return errUnavailable
	}
	return r.close(string(value))
}
