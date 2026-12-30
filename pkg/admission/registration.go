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
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	probeLimit        = 2 * time.Second
	registrationTTL   = 15
	metadataBootKey   = "pantheon.boot"
	metadataSIDKey    = "pantheon.sid"
	metadataShardKey  = "pantheon.shard"
	metadataShardsKey = "pantheon.shards"
)

type registrar struct {
	gate     *Gate
	check    Probe
	client   *clientv3.Client
	kv       pb.KVClient
	multiSID bool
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
	return newRegistrarWithMode(client, g, check, false)
}

func newRegistrarWithMode(client *clientv3.Client, g *Gate, check Probe, multiSID bool) *registrar {
	ctx, cancel := context.WithCancel(client.Ctx())
	return &registrar{gate: g, check: check, client: client, multiSID: multiSID, ctx: ctx, cancel: cancel,
		kv: pb.NewKVClient(client.ActiveConnection())}
}

func NewRegistrar(client *clientv3.Client, g *Gate, check Probe) (registry.Registrar, func(), error) {
	return NewRegistrarInDir(client, g, check, controlDir)
}

func NewRegistrarInDir(client *clientv3.Client, g *Gate, check Probe, dir string) (registry.Registrar, func(), error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, nil, err
	}
	stop, err := g.serve(dir)
	if err != nil {
		return nil, nil, err
	}
	r := newRegistrarWithMode(client, g, check, multiSID)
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

func validMetadataValue(v string) bool {
	if v == "" || strings.TrimSpace(v) != v {
		return false
	}
	for _, r := range v {
		if r <= 0x1f || r == 0x7f {
			return false
		}
	}
	return true
}

func validCommonMetadata(s *registry.ServiceInstance, id string) bool {
	md := s.Metadata
	if md == nil {
		return false
	}
	if md["svc"] != s.Name || md["ver"] != s.Version || md[metadataBootKey] != id {
		return false
	}
	for _, key := range []string{"profile", "color", "node"} {
		val, ok := md[key]
		if !ok || !validMetadataValue(val) {
			return false
		}
	}
	return true
}

func validSIDMetadata(md map[string]string) bool {
	raw, ok := md[metadataSIDKey]
	if !ok {
		return false
	}
	_, err := startup.ParseCanonicalPositiveSID(raw)
	return err == nil
}

func validShardMetadata(md map[string]string) bool {
	rawIdx, ok1 := md[metadataShardKey]
	rawCnt, ok2 := md[metadataShardsKey]
	if !ok1 || !ok2 {
		return false
	}
	index, e1 := strconv.ParseUint(rawIdx, 10, 31)
	count, e2 := strconv.ParseUint(rawCnt, 10, 31)
	return e1 == nil && e2 == nil && index < count &&
		strconv.FormatUint(index, 10) == rawIdx && strconv.FormatUint(count, 10) == rawCnt
}

// ValidInstance verifies that s carries exact service metadata keys and
// canonical values for boot id under the process multiSID mode.
//
// Common six keys (svc, ver, profile, color, node, pantheon.boot) are required
// for every service. Player requires canonical positive pantheon.sid (7 keys),
// Room requires pantheon.sid plus pantheon.shard and pantheon.shards (9 keys),
// and Broadcaster requires exactly 6 keys in single-server mode or 7 keys
// including canonical positive pantheon.sid in multi-SID mode.
func ValidInstance(s *registry.ServiceInstance, id string, multiSID bool) bool {
	if s == nil || len(id) != 26 || s.ID != id || !validMetadataValue(s.Version) || !validEndpoints(s.Endpoints) {
		return false
	}
	if !validCommonMetadata(s, id) {
		return false
	}
	md := s.Metadata
	switch s.Name {
	case "roma.player.service":
		return len(md) == 7 && validSIDMetadata(md)
	case "roma.room.service":
		return len(md) == 9 && validSIDMetadata(md) && validShardMetadata(md)
	case "roma.broadcaster.service":
		if multiSID {
			return len(md) == 7 && validSIDMetadata(md)
		}
		return len(md) == 6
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
	if !ValidInstance(s, node.BootID(), r.multiSID) || r.gate.Status().State != "starting" {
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
