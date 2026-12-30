package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type recordingFakeJanus struct {
	gatev1.UnimplementedPushServiceServer
	t      *testing.T
	queued string
	failed string

	mu   sync.Mutex
	seen []string
}

func (f *recordingFakeJanus) Push(ctx context.Context, req *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	assert.True(f.t, ok)
	assert.Equal(f.t, []string{downlinkColor}, md.Get(downlink.HeaderColor))
	assert.Equal(f.t, []string{downlinkSID}, md.Get(downlink.HeaderSID))

	body := req.GetBody()
	assert.Equal(f.t, downlink.AnnouncementMod, body.GetMod())
	assert.Equal(f.t, downlink.AnnouncementSeq, body.GetSeq())
	assert.Zero(f.t, body.GetObj())
	assert.Zero(f.t, body.GetDataVersion())

	f.mu.Lock()
	f.seen = append(f.seen, string(body.GetData()))
	f.mu.Unlock()

	failed := f.failed
	if failed == "" {
		failed = "0"
	}
	assert.NoError(f.t, grpc.SetTrailer(ctx, metadata.Pairs(
		downlink.TrailerQueued, f.queued,
		downlink.TrailerFailed, failed,
	)))
	return &gatev1.PushResponse{Pushed: f.queued != "0" && failed == "0"}, nil
}

func (f *recordingFakeJanus) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

func startRecordingFakeJanus(t *testing.T, queued, failed string) (string, *recordingFakeJanus) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	fake := &recordingFakeJanus{t: t, queued: queued, failed: failed}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, fake)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis.Addr().String(), fake
}

func TestParseLoopbackDiscoveryGates(t *testing.T) {
	t.Parallel()

	got, err := parseLoopbackDiscoveryGates([]string{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"})
	require.NoError(t, err)
	require.Equal(t, [3]string{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"}, got)

	for _, bad := range [][]string{
		nil,
		{},
		{"127.0.0.1:9101"},
		{"127.0.0.1:9101", "127.0.0.1:9102"},
		{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103", "127.0.0.1:9104"},
		{"127.0.0.1:9101", "127.0.0.1:9101", "127.0.0.1:9103"},
		{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9101"},
		{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9102"},
		{"10.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"192.0.2.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"127.0.0.2:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"[::1]:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"localhost:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"127.0.0.1:0", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"127.0.0.1:09101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{" 127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"grpc://127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"127.0.0.1:9101,127.0.0.1:9102", "127.0.0.1:9103", "127.0.0.1:9104"},
		{"--downlink", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"--downlink-discovery", "127.0.0.1:9102", "127.0.0.1:9103"},
	} {
		_, err := parseLoopbackDiscoveryGates(bad)
		require.Error(t, err, "args=%v", bad)
	}
}

func TestRunDownlinkDiscoveryCLIValidation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for _, args := range [][]string{
		{"--downlink-discovery"},
		{"--downlink-discovery", "127.0.0.1:9101"},
		{"--downlink-discovery", "127.0.0.1:9101", "127.0.0.1:9102"},
		{"--downlink-discovery", "127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103", "127.0.0.1:9104"},
		{"--downlink-discovery=127.0.0.1:9101"},
		{"--downlink-discovery=127.0.0.1:9101", "127.0.0.1:9102"},
		{"--downlink-discovery=127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103", "127.0.0.1:9104"},
		{"--downlink-discovery", "--downlink-discovery", "127.0.0.1:9101", "127.0.0.1:9102"},
		{"--downlink-discovery", "--downlink", "127.0.0.1:9101", "127.0.0.1:9102"},
		{"--downlink", "127.0.0.1:9101,127.0.0.1:9102", "--downlink-discovery", "127.0.0.1:9103"},
		{"--downlink-partial", "127.0.0.1:9101,127.0.0.1:9102", "--downlink-discovery", "127.0.0.1:9103"},
		{"--downlink-slow", "127.0.0.1:9101,127.0.0.1:9102", "--downlink-discovery", "127.0.0.1:9103"},
		{"--downlink", "--downlink-discovery"},
		{"--downlink-discovery", "127.0.0.1:9101", "127.0.0.1:9101", "127.0.0.1:9103"},
		{"--downlink-discovery", "10.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"},
		{"--downlink-discovery", "127.0.0.1:9101,127.0.0.1:9102", "127.0.0.1:9103", "127.0.0.1:9104"},
	} {
		var out bytes.Buffer
		require.Error(t, run(ctx, args, &out), "args=%v", args)
		require.Empty(t, out.String(), "args=%v", args)
	}
}

func TestRunDownlinkDiscoveryCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var out bytes.Buffer
	err := run(ctx, []string{"--downlink-discovery", "127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"}, &out)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, out.String())
}

func TestDiscoveryCatalogAndSnapshotSource(t *testing.T) {
	t.Parallel()

	// Deliberately pass ports in the default allocator start range to verify collision skipping.
	addrs := [3]string{"127.0.0.1:19000", "127.0.0.1:19001", "127.0.0.1:19002"}
	cat, err := newDemoDiscoveryCatalog(addrs)
	require.NoError(t, err)

	bootPattern := regexp.MustCompile(`^[A-Z2-7]{26}$`)
	require.Less(t, cat.other.boot, cat.gateA.boot)
	require.Less(t, cat.gateA.boot, cat.gateB.boot)
	require.Less(t, cat.gateB.boot, cat.gateC.boot)
	require.Less(t, cat.gateC.boot, cat.gateD.boot)
	require.Equal(t, cat.gateA.grpcAddr, cat.gateC.grpcAddr)
	require.NotEqual(t, cat.gateA.boot, cat.gateC.boot)

	allRecords := []demoGateRecord{cat.other, cat.gateA, cat.gateB, cat.gateC, cat.gateD}
	wantNodes := []string{"gate-a", "gate-a", "gate-b", "gate-c", "gate-d"}
	for i, rec := range allRecords {
		require.True(t, bootPattern.MatchString(rec.boot), "boot=%q", rec.boot)
		require.Equal(t, wantNodes[i], rec.node)
		require.Positive(t, rec.lease)

		kv, err := buildDiscoveryKV(rec, 7)
		require.NoError(t, err)
		require.Equal(t, discoveryKeyPrefix+rec.boot, string(kv.Key))
		require.Equal(t, rec.lease, kv.Lease)

		var inst registry.ServiceInstance
		require.NoError(t, json.Unmarshal(kv.Value, &inst))
		require.Equal(t, rec.boot, inst.ID)
		require.Equal(t, discoveryServiceName, inst.Name)
		require.Equal(t, discoveryVersion, inst.Version)
		require.Equal(t, map[string]string{
			"svc":           discoveryServiceName,
			"ver":           discoveryVersion,
			"node":          rec.node,
			"profile":       discoveryProfile,
			"color":         rec.color,
			"pantheon.boot": rec.boot,
		}, inst.Metadata)

		require.Len(t, inst.Endpoints, 6)
		seenPorts := make(map[uint16]struct{}, 6)
		schemeCounts := make(map[string]int, 5)
		for _, rawEP := range inst.Endpoints {
			u, parseErr := url.Parse(rawEP)
			require.NoError(t, parseErr)
			ap, apErr := netip.ParseAddrPort(u.Host)
			require.NoError(t, apErr)
			require.Equal(t, netip.AddrFrom4([4]byte{127, 0, 0, 1}), ap.Addr())
			require.NotZero(t, ap.Port())
			require.NotContains(t, seenPorts, ap.Port())
			seenPorts[ap.Port()] = struct{}{}
			schemeCounts[u.Scheme]++
			if u.Scheme == "ws" {
				require.Equal(t, "/ws", u.Path)
			} else {
				require.Empty(t, u.Path)
			}
			if u.Scheme == "grpc" {
				require.Equal(t, rec.grpcAddr, u.Host)
			}
		}
		require.Equal(t, map[string]int{
			"http": 2,
			"grpc": 1,
			"tcp":  1,
			"ws":   1,
			"kcp":  1,
		}, schemeCounts)
	}

	batches := discoveryBatches(cat)
	require.Len(t, batches, 7)
	wantTexts := []string{"发现1", "发现2", "发现3", "发现4", "发现5", "发现6", "发现7"}
	for i, batch := range batches {
		require.Equal(t, i+1, batch.round)
		require.Equal(t, wantTexts[i], batch.text)
		if batch.sourceErr == nil {
			require.Contains(t, batch.records, cat.other)
		}
	}

	src := new(demoDiscoverySource)
	require.NoError(t, src.setSnapshot(cat.gateB, cat.other, cat.gateA))

	resp, err := src.Get(t.Context(), discoveryKeyPrefix, clientv3.WithPrefix())
	require.NoError(t, err)
	require.NotNil(t, resp.Header)
	require.False(t, resp.More)
	require.EqualValues(t, 3, resp.Count)
	require.Len(t, resp.Kvs, 3)
	require.Equal(t, discoveryKeyPrefix+discoveryBootOther, string(resp.Kvs[0].Key))
	require.Equal(t, discoveryKeyPrefix+discoveryBootA, string(resp.Kvs[1].Key))
	require.Equal(t, discoveryKeyPrefix+discoveryBootB, string(resp.Kvs[2].Key))
	require.Equal(t, 1, src.callCount())

	// Mutating returned bytes must not corrupt stored snapshot.
	resp.Kvs[0].Value[0] = 'X'
	resp2, err := src.Get(t.Context(), discoveryKeyPrefix, clientv3.WithPrefix())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(resp2.Kvs[0].Value), "{"))

	// Reject wrong prefix or missing WithPrefix.
	_, err = src.Get(t.Context(), discoveryKeyPrefix)
	require.Error(t, err)
	_, err = src.Get(t.Context(), "/microservices/other/", clientv3.WithPrefix())
	require.Error(t, err)

	// Respect canceled context.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = src.Get(canceled, discoveryKeyPrefix, clientv3.WithPrefix())
	require.ErrorIs(t, err, context.Canceled)

	// Return injected error cleanly.
	src.setError(errDiscoverySourceUnavailable)
	_, err = src.Get(t.Context(), discoveryKeyPrefix, clientv3.WithPrefix())
	require.ErrorIs(t, err, errDiscoverySourceUnavailable)
}

func TestVerifyDiscoveryResultContracts(t *testing.T) {
	t.Parallel()
	cat, err := newDemoDiscoveryCatalog([3]string{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"})
	require.NoError(t, err)
	batches := discoveryBatches(cat)

	okObs := observedBroadcastCall{calls: 1}
	unavailErr := status.Error(codes.Unavailable, "gate discovery unavailable")
	unavailObs := observedBroadcastCall{calls: 1, err: unavailErr}
	partialErr := status.Error(codes.Internal, "partial failure")
	partialObs := observedBroadcastCall{
		calls: 1,
		err:   partialErr,
		trailer: metadata.Pairs(
			downlink.TrailerGates, "2",
			downlink.TrailerResults, "queued,unknown",
		),
	}

	// Batch 1 (healthy: [queued])
	require.NoError(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, nil, okObs))
	require.Error(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, nil, observedBroadcastCall{calls: 0}))
	require.Error(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, nil, observedBroadcastCall{calls: 2}))
	require.Error(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, errors.New("rpc err"), okObs))
	require.Error(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, nil, observedBroadcastCall{calls: 1, err: errors.New("raw err")}))
	require.Error(t, verifyDiscoveryResult(batches[0], downlink.Report{Results: []downlink.Status{downlink.StatusEmpty}}, nil, okObs))

	// Batches 4 & 6 (empty / source error: raw codes.Unavailable + no gates/results trailer + ErrUnavailable)
	for _, spec := range []discoveryBatchSpec{batches[3], batches[5]} {
		require.NoError(t, verifyDiscoveryResult(spec, downlink.Report{}, errors.Join(downlink.ErrUnavailable, unavailErr), unavailObs))
		require.NoError(t, verifyDiscoveryResult(spec, downlink.Report{}, errors.Join(downlink.ErrUnavailable, unavailErr), observedBroadcastCall{
			calls:   1,
			err:     unavailErr,
			trailer: metadata.Pairs("x-other", "1"),
		}))
		require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, nil, okObs))
		require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, errors.New("other"), unavailObs))
		require.Error(t, verifyDiscoveryResult(spec, downlink.Report{Results: []downlink.Status{downlink.StatusQueued}}, errors.Join(downlink.ErrUnavailable, unavailErr), unavailObs))
		require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, errors.Join(downlink.ErrUnavailable, unavailErr), observedBroadcastCall{calls: 0, err: unavailErr}))
		require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, errors.Join(downlink.ErrUnavailable, unavailErr), observedBroadcastCall{calls: 2, err: unavailErr}))

		// Reject unexpected raw gRPC errors even when ParseReport maps them to ErrUnavailable.
		for _, badRaw := range []error{
			nil,
			status.Error(codes.Internal, "other service failure"),
			status.Error(codes.PermissionDenied, "domain mismatch"),
			status.Error(codes.InvalidArgument, "invalid announcement"),
			status.Error(codes.DeadlineExceeded, "timeout"),
			errors.New("non-status error"),
		} {
			_, parsedErr := downlink.ParseReport(nil, badRaw)
			require.ErrorIs(t, parsedErr, downlink.ErrUnavailable)
			require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, parsedErr, observedBroadcastCall{calls: 1, err: badRaw}))
		}

		// Reject spoofed/corrupt gates or results trailers even when raw status is codes.Unavailable.
		for _, badTrailer := range []metadata.MD{
			metadata.Pairs(downlink.TrailerGates, "bad", downlink.TrailerResults, "bad"),
			metadata.Pairs(downlink.TrailerGates, "1", downlink.TrailerResults, "queued"),
			metadata.Pairs(downlink.TrailerGates, "1"),
			metadata.Pairs(downlink.TrailerResults, "unknown"),
		} {
			_, parsedErr := downlink.ParseReport(badTrailer, unavailErr)
			require.ErrorIs(t, parsedErr, downlink.ErrUnavailable)
			require.Error(t, verifyDiscoveryResult(spec, downlink.Report{}, parsedErr, observedBroadcastCall{
				calls:   1,
				err:     unavailErr,
				trailer: badTrailer,
			}))
		}
	}

	// Batch 5 (business failure: [queued, unknown] with non-ErrUnavailable error)
	require.NoError(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}}, partialErr, partialObs))
	require.Error(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}}, nil, okObs))
	require.Error(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}}, partialErr, okObs))
	require.Error(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown}}, downlink.ErrUnavailable, partialObs))
	require.Error(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusUnknown, downlink.StatusQueued}}, partialErr, partialObs))
	require.Error(t, verifyDiscoveryResult(batches[4], downlink.Report{Results: []downlink.Status{downlink.StatusQueued, downlink.StatusQueued}}, partialErr, partialObs))
}

type stubBroadcastClientConn struct {
	calls   int
	err     error
	trailer metadata.MD
}

func (s *stubBroadcastClientConn) Invoke(_ context.Context, _ string, _, _ any, opts ...grpc.CallOption) error {
	s.calls++
	for _, opt := range opts {
		if t, ok := opt.(grpc.TrailerCallOption); ok && t.TrailerAddr != nil {
			*t.TrailerAddr = s.trailer.Copy()
		}
	}
	return s.err
}

func (*stubBroadcastClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("unexpected stream call")
}

func TestObservingClientConnPassiveObservation(t *testing.T) {
	t.Parallel()
	cat, err := newDemoDiscoveryCatalog([3]string{"127.0.0.1:9101", "127.0.0.1:9102", "127.0.0.1:9103"})
	require.NoError(t, err)
	batches := discoveryBatches(cat)
	batch4 := batches[3]

	// 1. Exact discovery failure: codes.Unavailable + no gates/results trailer passes Batch 4.
	unavailErr := status.Error(codes.Unavailable, "gate discovery unavailable")
	stub := &stubBroadcastClientConn{err: unavailErr}
	observer := &observingClientConn{base: stub}
	var callerTrailer metadata.MD
	rpcErr := observer.Invoke(t.Context(), "/broadcaster.service.push.v1.PushService/Broadcast", nil, nil, grpc.Trailer(&callerTrailer))
	require.Equal(t, unavailErr, rpcErr)
	require.Equal(t, 1, stub.calls)
	report, parsedErr := downlink.ParseReport(callerTrailer, rpcErr)
	require.NoError(t, verifyDiscoveryResult(batch4, report, parsedErr, observer.snapshot()))

	// 2. Non-Unavailable service error still maps to ErrUnavailable in ParseReport, but observer rejects it.
	observer.reset()
	stub.err = status.Error(codes.Internal, "downstream panic")
	stub.trailer = nil
	callerTrailer = nil
	rpcErr = observer.Invoke(t.Context(), "/broadcaster.service.push.v1.PushService/Broadcast", nil, nil, grpc.Trailer(&callerTrailer))
	report, parsedErr = downlink.ParseReport(callerTrailer, rpcErr)
	require.ErrorIs(t, parsedErr, downlink.ErrUnavailable)
	require.Error(t, verifyDiscoveryResult(batch4, report, parsedErr, observer.snapshot()))

	// 3. Corrupt report trailer with codes.Unavailable still maps to ErrUnavailable, but observer rejects it.
	observer.reset()
	stub.err = unavailErr
	stub.trailer = metadata.Pairs(downlink.TrailerGates, "bad", downlink.TrailerResults, "bad")
	callerTrailer = nil
	rpcErr = observer.Invoke(t.Context(), "/broadcaster.service.push.v1.PushService/Broadcast", nil, nil, grpc.Trailer(&callerTrailer))
	report, parsedErr = downlink.ParseReport(callerTrailer, rpcErr)
	require.ErrorIs(t, parsedErr, downlink.ErrUnavailable)
	require.Error(t, verifyDiscoveryResult(batch4, report, parsedErr, observer.snapshot()))

	// 4. Raw OK with malformed/missing trailer maps to ErrUnavailable, but observer rejects it.
	observer.reset()
	stub.err = nil
	stub.trailer = metadata.Pairs(downlink.TrailerGates, "2", downlink.TrailerResults, "queued")
	callerTrailer = nil
	rpcErr = observer.Invoke(t.Context(), "/broadcaster.service.push.v1.PushService/Broadcast", nil, nil, grpc.Trailer(&callerTrailer))
	report, parsedErr = downlink.ParseReport(callerTrailer, rpcErr)
	require.ErrorIs(t, parsedErr, downlink.ErrUnavailable)
	require.Error(t, verifyDiscoveryResult(batch4, report, parsedErr, observer.snapshot()))

	// 5. Fallback trailer capture works when caller omits grpc.Trailer option, and snapshot is isolated from mutation.
	observer.reset()
	stub.err = unavailErr
	stub.trailer = metadata.Pairs(downlink.TrailerResults, "corrupt")
	rpcErr = observer.Invoke(t.Context(), "/broadcaster.service.push.v1.PushService/Broadcast", nil, nil)
	require.Equal(t, unavailErr, rpcErr)
	snap := observer.snapshot()
	require.Equal(t, []string{"corrupt"}, snap.trailer.Get(downlink.TrailerResults))
	snap.trailer.Set(downlink.TrailerResults, "mutated")
	require.Equal(t, []string{"corrupt"}, observer.snapshot().trailer.Get(downlink.TrailerResults))
	require.Equal(t, 5, stub.calls)
}

func TestBroadcastDemoDownlinkDiscovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	addrA, fakeA := startRecordingFakeJanus(t, "1", "0")
	addrB, fakeB := startRecordingFakeJanus(t, "1", "0")

	var lc net.ListenConfig
	closedLis, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	closedD := closedLis.Addr().String()
	require.NoError(t, closedLis.Close())

	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"--downlink-discovery", addrA, addrB, closedD}, &out))
	require.Equal(t, discoverySuccessMarker+"\n", out.String())
	require.Equal(t, []string{"发现1", "发现2", "发现5", "发现7"}, fakeA.messages())
	require.Equal(t, []string{"发现2", "发现3"}, fakeB.messages())
}

func TestBroadcastDemoDownlinkDiscoveryCounterexamples(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Gate A failing must abort without printing DISCOVERY_SENT.
	failA, _ := startRecordingFakeJanus(t, "0", "1")
	okB, _ := startRecordingFakeJanus(t, "1", "0")
	var lc net.ListenConfig
	closedLis, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	closedD := closedLis.Addr().String()
	require.NoError(t, closedLis.Close())

	var out bytes.Buffer
	require.Error(t, run(ctx, []string{"--downlink-discovery", failA, okB, closedD}, &out))
	require.Empty(t, out.String())

	// Alive D returning queued must fail Batch 5 expectation ([queued, unknown]) without printing DISCOVERY_SENT.
	okA, _ := startRecordingFakeJanus(t, "1", "0")
	aliveD, _ := startRecordingFakeJanus(t, "1", "0")
	require.Error(t, run(ctx, []string{"--downlink-discovery", okA, okB, aliveD}, &out))
	require.Empty(t, out.String())
}

type memPipeAddr string

func (a memPipeAddr) Network() string { return "pipe" }
func (a memPipeAddr) String() string  { return string(a) }

type memPipeListener struct {
	addr   memPipeAddr
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemPipeListener(addr string) *memPipeListener {
	return &memPipeListener{
		addr:   memPipeAddr(addr),
		ch:     make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *memPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memPipeListener) Addr() net.Addr { return l.addr }

func (l *memPipeListener) dial(ctx context.Context) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c1:
		return c2, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, io.EOF
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func startInMemoryFakeJanus(t *testing.T, addr string) (*memPipeListener, *recordingFakeJanus) {
	t.Helper()
	lis := newMemPipeListener(addr)
	fake := &recordingFakeJanus{t: t, queued: "1", failed: "0"}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, fake)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis, fake
}

func TestDiscoveryDispatcherSevenBatchesInMemory(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	addrs := [3]string{"127.0.0.1:29101", "127.0.0.1:29102", "127.0.0.1:29103"}
	lisA, fakeA := startInMemoryFakeJanus(t, addrs[0])
	lisB, fakeB := startInMemoryFakeJanus(t, addrs[1])

	cat, err := newDemoDiscoveryCatalog(addrs)
	require.NoError(t, err)

	src := new(demoDiscoverySource)
	dispatcher, closeDispatcher, err := data.NewDiscoveryGateDispatcher(src, discoveryProfile, downlinkColor, false, discoverySIDInt)
	require.NoError(t, err)
	defer closeDispatcher()

	dispatcher.SetDialOptions(grpc.WithContextDialer(func(dialCtx context.Context, target string) (net.Conn, error) {
		switch target {
		case addrs[0]:
			return lisA.dial(dialCtx)
		case addrs[1]:
			return lisB.dial(dialCtx)
		case addrs[2]:
			return nil, errors.New("connection refused")
		default:
			t.Errorf("unexpected dial target %q", target)
			return nil, errors.New("unexpected dial target")
		}
	}))

	discard := slog.New(slog.DiscardHandler)
	pub := domain.NewPubDomain(nil, nil, dispatcher, discard)
	uc := biz.NewBroadcasterUsecase(pub, discard)

	for _, batch := range discoveryBatches(cat) {
		if batch.sourceErr != nil {
			src.setError(batch.sourceErr)
		} else {
			require.NoError(t, src.setSnapshot(batch.records...))
		}
		prevCalls := src.callCount()
		bodies := []*push.PushBody{{
			Mod:         downlink.AnnouncementMod,
			Seq:         downlink.AnnouncementSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(batch.text),
		}}
		report, rpcErr := uc.BroadcastWithReport(ctx, downlinkColor, discoverySIDInt, bodies)
		require.Equal(t, prevCalls+1, src.callCount(), "batch %d", batch.round)
		var trailer metadata.MD
		if len(report.Results) > 0 {
			trailer = report.Trailer()
		}
		parsedReport, parsedErr := downlink.ParseReport(trailer, rpcErr)
		obs := observedBroadcastCall{calls: 1, err: rpcErr, trailer: trailer}
		require.NoError(t, verifyDiscoveryResult(batch, parsedReport, parsedErr, obs), "batch %d", batch.round)
	}

	require.Equal(t, []string{"发现1", "发现2", "发现5", "发现7"}, fakeA.messages())
	require.Equal(t, []string{"发现2", "发现3"}, fakeB.messages())
}
