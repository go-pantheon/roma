package data

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestDiscoveryConfigurableMaxGatesAbove16(t *testing.T) {
	t.Parallel()

	makeN := func(n int) []*mvccpb.KeyValue {
		kvs := make([]*mvccpb.KeyValue, 0, n)
		for i := 0; i < n; i++ {
			boot := fmt.Sprintf("%c%s", 'A'+(i%26), strings.Repeat("Z", 24)+fmt.Sprintf("%c", 'A'+(i/26)))
			node := fmt.Sprintf("gate-%d", i+1)
			ip := fmt.Sprintf("10.0.1.%d", i+1)
			kvs = append(kvs, makeGateKV(t, makeGateInstance(boot, "DEV", "blue", node, ip, 9100), 10))
		}
		return kvs
	}

	src := &stubSnapshotSource{}
	disp, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	defer cleanup()

	require.Error(t, disp.SetMaxGates(0))
	require.Error(t, disp.SetMaxGates(downlink.HardMaxGates+1))
	require.NoError(t, disp.SetMaxGates(24))

	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: makeN(20)}, nil
	})
	gates20, err := disp.discovery.snapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, gates20, 20)

	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: makeN(25)}, nil
	})
	_, err = disp.discovery.snapshot(t.Context())
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
}

func TestDiscoveryForeignEnvBadRowsIsolated(t *testing.T) {
	t.Parallel()

	bootGood := strings.Repeat("A", 26)
	bootForeign1 := strings.Repeat("B", 26)
	bootForeign2 := strings.Repeat("C", 26)
	bootSameBad := strings.Repeat("D", 26)

	goodKV := makeGateKV(t, makeGateInstance(bootGood, "DEV", "blue", "gate-a", "10.0.0.1", 8100), 1)
	// Foreign profile with invalid deploymentID "-BAD".
	foreignBadProfileKV := makeGateKV(t, makeGateInstance(bootForeign1, "-BAD", "green", "gate-b", "10.0.0.2", 8100), 1)
	// Foreign color with extra metadata and broken endpoint list.
	foreignBadColorKV := &mvccpb.KeyValue{
		Key:   []byte(gateDiscoveryPrefix + bootForeign2),
		Value: []byte(`{"id":"` + bootForeign2 + `","name":"janus.gate.interface","version":"v1","metadata":{"svc":"janus.gate.interface","profile":"DEV","color":"green","extra":"x"},"endpoints":["bad://url"]}`),
		Lease: 1,
	}

	src := &stubSnapshotSource{}
	disp, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	defer cleanup()

	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{foreignBadProfileKV, foreignBadColorKV, goodKV}}, nil
	})
	got, err := disp.discovery.snapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, bootGood, got[0].boot)

	// Matching (profile, color) malformed record MUST still fail closed.
	sameEnvBadKV := &mvccpb.KeyValue{
		Key:   []byte(gateDiscoveryPrefix + bootSameBad),
		Value: []byte(`{"id":"` + bootSameBad + `","name":"janus.gate.interface","version":"v1","metadata":{"svc":"janus.gate.interface","profile":"DEV","color":"blue"},"endpoints":["bad://url"]}`),
		Lease: 1,
	}
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{goodKV, sameEnvBadKV}}, nil
	})
	_, err = disp.discovery.snapshot(t.Context())
	require.ErrorIs(t, err, ErrDiscoverySnapshot)
}

func TestDiscoveryReusesConnByBootAndEvictsRemovedBoot(t *testing.T) {
	t.Parallel()

	bootA := strings.Repeat("A", 26)
	bootB := strings.Repeat("B", 26)
	gateA := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))
	gateB := newBufGateServer(t, true, metadata.Pairs(downlink.TrailerQueued, "1", downlink.TrailerFailed, "0"))

	var openConns, totalDials atomic.Int32
	dialer := grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
		var lis interface {
			DialContext(context.Context) (net.Conn, error)
		}
		switch target {
		case "127.0.0.1:19102":
			lis = gateA.lis
		case "127.0.0.1:19202":
			lis = gateB.lis
		default:
			return nil, fmt.Errorf("unexpected target %s", target)
		}
		conn, err := lis.DialContext(ctx)
		if err != nil {
			return nil, err
		}
		openConns.Add(1)
		totalDials.Add(1)
		return &trackedConn{Conn: conn, onClose: func() { openConns.Add(-1) }}, nil
	})

	kvA := makeGateKV(t, makeGateInstance(bootA, "DEV", "blue", "gate-a", "127.0.0.1", 19100), 10)
	kvB := makeGateKV(t, makeGateInstance(bootB, "DEV", "blue", "gate-b", "127.0.0.1", 19200), 10)
	src := &stubSnapshotSource{}
	disp, cleanup, err := NewDiscoveryGateDispatcher(src, "DEV", "blue", false, 1)
	require.NoError(t, err)
	disp.SetDialOptions(dialer)

	// 1. A+B dials 2 connections.
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA, kvB}}, nil
	})
	rep, err := disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("r1"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusQueued}, rep.Results)
	require.EqualValues(t, 2, totalDials.Load())
	require.EqualValues(t, 2, openConns.Load())

	// 2. Repeated broadcast with same boots reuses both connections (zero new dials).
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("r2"))
	require.NoError(t, err)
	require.True(t, rep.AllAccepted())
	require.EqualValues(t, 2, totalDials.Load())
	require.EqualValues(t, 2, openConns.Load())

	// 3. Dropping B evicts B's pooled connection while reusing A's.
	src.setFn(func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return &clientv3.GetResponse{Kvs: []*mvccpb.KeyValue{kvA}}, nil
	})
	rep, err = disp.BroadcastWithError(t.Context(), "blue", 1, announcementBody("r3"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued}, rep.Results)
	require.EqualValues(t, 2, totalDials.Load())
	require.EqualValues(t, 1, openConns.Load())

	// 4. Cleanup closes all remaining pooled connections.
	cleanup()
	require.Zero(t, openConns.Load())
}

//nolint:paralleltest // modifies process environment via t.Setenv.
func TestBroadcastDisableLegacyRedisEnv(t *testing.T) {
	unset := func(key string) {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	unset(downlink.BroadcastDiscoveryEnv)
	unset(downlink.BroadcastGatesEnv)
	t.Setenv(downlink.BroadcastDisableRedisEnv, "1")
	_, _, err := NewGateDispatcherForBroadcaster(nil, nil, core.SingleServerScope())
	require.Error(t, err)

	// Valid when discovery mode is configured alongside BroadcastDisableRedisEnv=1.
	t.Setenv(downlink.BroadcastDiscoveryEnv, "1")
	t.Setenv(downlink.BroadcastMaxGatesEnv, "24")
	var fakeClient clientv3.Client
	d, cleanup, err := NewGateDispatcherForBroadcaster(&fakeClient, &conf.Label{Profile: "DEV", Color: "blue"}, core.SingleServerScope())
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, 24, d.discovery.effectiveMaxGates())
}
