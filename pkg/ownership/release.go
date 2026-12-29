package ownership

import (
	"context"
	"errors"
	"strings"
	"time"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

// BeginShutdown hands progress tracking to the bounded final checkpoint.
// Pre-drain alone must never disarm the business queue watchdog.
func BeginShutdown(node Node, limit time.Duration) {
	if n, ok := node.(*boot); ok && n.slot != "" {
		n.mu.Lock()
		now := time.Now()
		if n.valid(now) && n.shutdownUntil.IsZero() {
			n.shutdownUntil = now.Add(limit + stallLimit)
		}
		n.mu.Unlock()
	}
}

func (n *boot) lose() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lost = true
	n.retire()
}

// StopBoot joins renewal and probes without writing to the registry.
func StopBoot(node Node) {
	node.Retire()
	if n, ok := node.(*boot); ok {
		<-n.done
	}
}

// ReleaseBoot is called after registration is gone, or before publication.
// A concurrent negative renewal remains decisive even during intentional stop.
func ReleaseBoot(node Node) error {
	n, ok := node.(*boot)
	if !ok || n.slot == "" {
		return ErrFenced
	}
	alive, err := n.Alive(context.Background(), n.id)
	n.mu.Lock()
	valid := n.valid(time.Now())
	n.retire()
	n.mu.Unlock()
	<-n.done
	if err != nil {
		return err
	}
	n.mu.Lock()
	lost := n.lost
	n.mu.Unlock()
	if !alive || !valid || lost || !n.sameTarget(n.client) {
		return ErrFenced
	}
	return n.revokeLease(n.lease)
}

func (b BootRecord) RevokeRegistration(id clientv3.LeaseID) error {
	if b.owner == nil || id == b.Lease || !b.owner.Valid() {
		return ErrFenced
	}
	return b.owner.revokeLease(id)
}

// Bypass clientv3.Lease's repeatable revoke. Cancel the etcd
// interceptor's retry budget at the end of the first underlying RPC.
func (n *boot) revokeLease(id clientv3.LeaseID) error {
	c, cluster := n.client, n.cluster
	if cluster == 0 || id == 0 || !n.sameTarget(c) {
		if n.slot != "" && !n.sameTarget(c) {
			n.lose()
		}
		return ErrFenced
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcLimit)
	defer cancel()
	ttl, err := c.TimeToLive(ctx, id, clientv3.WithAttachedKeys())
	if !n.sameTarget(c) {
		if n.slot != "" {
			n.lose()
		}
		return ErrFenced
	}
	if err != nil {
		return err
	}
	if ttl == nil || ttl.ID != id || ttl.GetClusterId() != cluster || ttl.TTL <= 0 {
		return ErrFenced
	}
	// This check and revoke are separate RPCs. The lease must remain private.
	if !n.matchesAttachments(id, ttl.Keys) {
		return ErrFenced
	}
	client := pb.NewLeaseClient(c.ActiveConnection())
	if c.ActiveConnection() == nil {
		var ok bool
		client, ok = c.Lease.(pb.LeaseClient)
		if !ok {
			return ErrFenced
		}
	}
	resp, err := client.LeaseRevoke(ctx, &pb.LeaseRevokeRequest{ID: int64(id)}, grpc.OnFinish(func(err error) {
		if err != nil {
			cancel()
		}
	}))
	if !n.sameTarget(c) {
		if n.slot != "" {
			n.lose()
		}
		return ErrFenced
	}
	err = rpctypes.Error(err)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return errors.Join(ErrFenced, err)
	}
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if resp == nil || resp.Header.GetClusterId() != cluster {
		return ErrFenced
	}
	return nil
}

func (n *boot) matchesAttachments(id clientv3.LeaseID, keys [][]byte) bool {
	// A rejected boot creation has no publication revision. The registration
	// lease is also empty after exact deletion or a rejected publication.
	if id != n.lease || n.revision == 0 {
		return len(keys) == 0
	}
	bootKey := n.prefix + n.id
	challenge := "/pantheon/challenges/" + strings.TrimPrefix(bootKey, "/pantheon/boots/")
	switch len(keys) {
	case 1:
		return string(keys[0]) == bootKey
	case 2:
		return string(keys[0]) == bootKey && string(keys[1]) == challenge ||
			string(keys[1]) == bootKey && string(keys[0]) == challenge
	default:
		return false
	}
}
