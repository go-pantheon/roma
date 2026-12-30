package data

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"google.golang.org/grpc"
)

type gateTarget struct {
	addr string
	cc   *grpc.ClientConn
}

// GateDispatcher fans out validated public announcements directly to either a
// static ordered set of trusted Janus gate gRPC endpoints or a per-batch
// consistent etcd discovery snapshot, once per gate, with no retry.
type GateDispatcher struct {
	targets   []gateTarget
	discovery *gateDiscovery
	timeout   time.Duration
	closed    atomic.Bool
}

// NewGateDispatcherFromEnv constructs a static GateDispatcher when
// PANTHEON_BROADCAST_GATES is set. When neither static nor discovery is set,
// it returns (nil, noop, nil) so legacy Redis broadcast remains active.
func NewGateDispatcherFromEnv() (*GateDispatcher, func(), error) {
	cfg, err := downlink.LoadBroadcastConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	switch cfg.Mode {
	case downlink.BroadcastModeRedis:
		return nil, func() {}, nil
	case downlink.BroadcastModeStatic:
		return NewGateDispatcher(cfg.Gates)
	default:
		return nil, nil, errors.New("broadcast discovery requires etcd snapshot source and scope")
	}
}

// NewGateDispatcher validates static IPv4:port targets and prepares direct
// no-retry, no-proxy gRPC client connections in configured order.
func NewGateDispatcher(gates []string, opts ...grpc.DialOption) (*GateDispatcher, func(), error) {
	if len(gates) == 0 {
		return nil, nil, errors.New("empty gate list")
	}
	validated, err := downlink.ParseGates(strings.Join(gates, ","))
	if err != nil {
		return nil, nil, err
	}
	targets := make([]gateTarget, 0, len(validated))
	closeAll := func() {
		for _, t := range targets {
			if t.cc != nil {
				_ = t.cc.Close()
			}
		}
	}
	for _, addr := range validated {
		cc, dialErr := downlink.DialGate(addr, opts...)
		if dialErr != nil {
			closeAll()
			return nil, nil, dialErr
		}
		targets = append(targets, gateTarget{addr: addr, cc: cc})
	}
	var once sync.Once
	cleanup := func() {
		once.Do(closeAll)
	}
	return &GateDispatcher{
		targets: targets,
		timeout: downlink.DefaultGateTimeout,
	}, cleanup, nil
}

// Enabled reports whether direct gate broadcast mode (static or discovery) is active.
func (d *GateDispatcher) Enabled() bool {
	return d != nil && (len(d.targets) > 0 || d.discovery != nil)
}

// SetTimeout overrides the per-gate bounded call timeout (for testing).
func (d *GateDispatcher) SetTimeout(timeout time.Duration) {
	if d != nil && timeout > 0 {
		d.timeout = timeout
	}
}

// Broadcast invokes Janus PushService.Push once per target gate with a bounded
// per-gate timeout, preserving deterministic gate order.
func (d *GateDispatcher) Broadcast(ctx context.Context, color string, sid int64, body *v1.PushBody) downlink.Report {
	report, _ := d.BroadcastWithError(ctx, color, sid, body)
	return report
}

// BroadcastWithError performs one direct gate broadcast batch and returns any
// pre-delivery domain or discovery snapshot failure without a partial report.
func (d *GateDispatcher) BroadcastWithError(ctx context.Context, color string, sid int64, body *v1.PushBody) (downlink.Report, error) {
	if !d.Enabled() {
		return downlink.Report{}, nil
	}
	if d.discovery != nil {
		return d.broadcastDiscovery(ctx, color, sid, body)
	}
	timeout := d.timeout
	if timeout <= 0 {
		timeout = downlink.DefaultGateTimeout
	}
	results := make([]downlink.Status, len(d.targets))
	var wg sync.WaitGroup
	wg.Add(len(d.targets))
	for i, target := range d.targets {
		go func(idx int, t gateTarget) {
			defer wg.Done()
			gateCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			results[idx] = downlink.PushGate(gateCtx, t.cc, color, sid, body)
		}(i, target)
	}
	wg.Wait()
	return downlink.Report{Results: results}, nil
}
