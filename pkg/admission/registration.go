package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/ownership"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const probeLimit = 2 * time.Second

type registrar struct {
	registry.Registrar
	gate   *Gate
	check  Probe
	client leaseReader
	ctx    context.Context
	cancel context.CancelFunc
	watch  sync.WaitGroup
	mu     sync.Mutex
}

func NewRegistrar(client *clientv3.Client, g *Gate, check Probe) (registry.Registrar, func(), error) {
	stop, err := g.serve(controlDir)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(client.Ctx())
	r := &registrar{Registrar: etcd.New(client, etcd.Context(ctx)), gate: g, check: check, client: client, ctx: ctx, cancel: cancel}
	return r, func() {
		cancel()
		r.watch.Wait()
		stop()
	}, nil
}

func (g *Gate) eligible(ctx context.Context, check Probe) error {
	if err := check(ctx); err != nil {
		if errors.Is(err, errCollectionChanged) {
			g.fail(err)
			g.node.Retire()
		}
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

// Refresh permits recovery only after a fresh dependency, registration and boot check.
func (g *Gate) Refresh(ctx context.Context, check Probe) {
	start := time.Now()
	read, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	g.refresh(g.eligible(read, check) == nil, start)
}

func validEndpoints(endpoints []string) bool {
	if len(endpoints) != 3 {
		return false
	}
	seen := make(map[string]bool, 3)
	rpc := 0
	for _, address := range endpoints {
		u, err := url.Parse(address)
		if err != nil || u.Hostname() == "" || u.User != nil || seen[u.Host] || net.ParseIP(u.Hostname()).IsUnspecified() {
			return false
		}
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return false
		}
		switch u.Scheme {
		case "grpc":
			rpc++
		case "http":
		default:
			return false
		}
		seen[u.Host] = true
	}
	return rpc == 1
}

// Kratos builds each endpoint (binding all three listeners) before Register.
// Recheck the boot and dependencies here, regardless of the launcher.
func (r *registrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if s.ID != r.gate.node.BootID() || s.Metadata["pantheon.boot"] != s.ID || s.Name == "" || !validEndpoints(s.Endpoints) {
		return errUnavailable
	}
	value, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := r.gate.eligible(ctx, r.check); err != nil {
		return err
	}
	if err := r.Registrar.Register(ctx, s); err != nil {
		return err
	}
	key := "/microservices/" + s.Name + "/" + s.ID
	r.watch.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for r.ctx.Err() == nil {
			r.gate.Refresh(r.ctx, func(read context.Context) error {
				if err := r.check(read); err != nil {
					return err
				}
				if !registered(read, r.client, key, value) {
					return errUnavailable
				}
				return nil
			})
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return nil
}

type leaseReader interface {
	Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error)
	TimeToLive(context.Context, clientv3.LeaseID, ...clientv3.LeaseOption) (*clientv3.LeaseTimeToLiveResponse, error)
}

// Kratos GetService discards the lease. Compare the exact registration at the
// pinned etcd adapter's key, including endpoints, metadata and boot.
func registered(ctx context.Context, c leaseReader, key string, value []byte) bool {
	resp, err := c.Get(ctx, key)
	if err != nil || len(resp.Kvs) != 1 {
		return false
	}
	row := resp.Kvs[0]
	if row.Lease == 0 || string(row.Key) != key || !bytes.Equal(row.Value, value) {
		return false
	}
	ttl, err := c.TimeToLive(ctx, clientv3.LeaseID(row.Lease))
	return err == nil && ttl.ID == clientv3.LeaseID(row.Lease) && ttl.TTL > int64(freshness/time.Second)
}

func (r *registrar) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel()
	r.watch.Wait()
	if err := r.Registrar.Deregister(ctx, s); err != nil {
		return errors.Join(r.gate.Err(), err)
	}
	return nil
}
