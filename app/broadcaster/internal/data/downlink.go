package data

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"google.golang.org/grpc"
)

type gateTarget struct {
	addr string
	cc   *grpc.ClientConn
}

// GateDispatcher fans out validated public announcements directly to a static
// ordered set of trusted Janus gate gRPC endpoints, once per gate, with no retry.
type GateDispatcher struct {
	targets []gateTarget
	timeout time.Duration
}

// NewGateDispatcherFromEnv constructs a GateDispatcher when PANTHEON_BROADCAST_GATES
// is set. When unset, it returns (nil, noop, nil) so legacy Redis broadcast remains active.
func NewGateDispatcherFromEnv() (*GateDispatcher, func(), error) {
	gates, err := downlink.LoadGatesFromEnv()
	if err != nil {
		return nil, nil, err
	}
	if len(gates) == 0 {
		return nil, func() {}, nil
	}
	return NewGateDispatcher(gates)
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

// Enabled reports whether direct gate broadcast mode is active.
func (d *GateDispatcher) Enabled() bool {
	return d != nil && len(d.targets) > 0
}

// SetTimeout overrides the per-gate bounded call timeout (for testing).
func (d *GateDispatcher) SetTimeout(timeout time.Duration) {
	if d != nil && timeout > 0 {
		d.timeout = timeout
	}
}

// Broadcast invokes Janus PushService.Push once per configured gate with a
// bounded per-gate timeout, preserving exact configured gate order.
func (d *GateDispatcher) Broadcast(ctx context.Context, color string, sid int64, body *v1.PushBody) downlink.Report {
	if !d.Enabled() {
		return downlink.Report{}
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
	return downlink.Report{Results: results}
}
