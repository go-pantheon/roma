package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/biz"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/domain"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app/broadcaster/service"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	broadcasterclient "github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/downlink"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

const (
	discoveryServiceName   = "janus.gate.interface"
	discoveryKeyPrefix     = "/microservices/" + discoveryServiceName + "/"
	discoveryBootMetaKey   = "pantheon.boot"
	discoveryProfile       = "DEV"
	discoveryVersion       = "v0.0.1"
	discoveryOtherColor    = "green"
	discoverySuccessMarker = "DISCOVERY_SENT"
	discoveryTimeout       = 20 * time.Second
	discoverySIDInt        = int64(1)

	discoveryBootOther = "GAAAAAAAAAAAAAAAAAAAAAAAAA"
	discoveryBootA     = "GATEAAAAAAAAAAAAAAAAAAAAAA"
	discoveryBootB     = "GATEBBBBBBBBBBBBBBBBBBBBBB"
	discoveryBootC     = "GATECCCCCCCCCCCCCCCCCCCCCC"
	discoveryBootD     = "GATEDDDDDDDDDDDDDDDDDDDDDD"
)

var errDiscoverySourceUnavailable = errors.New("simulated discovery snapshot error")

var _ data.GateSnapshotSource = (*demoDiscoverySource)(nil)

func parseLoopbackDiscoveryGates(args []string) ([3]string, error) {
	var out [3]string
	if len(args) != len(out) {
		return out, fmt.Errorf("预期 3 个本地网关地址，实际 %d 个", len(args))
	}
	loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	seen := make(map[netip.AddrPort]struct{}, len(args))
	for i, raw := range args {
		if raw == "" || strings.TrimSpace(raw) != raw {
			return out, fmt.Errorf("非法网关地址：%q", raw)
		}
		ap, err := netip.ParseAddrPort(raw)
		if err != nil {
			return out, fmt.Errorf("非法网关地址 %q：%w", raw, err)
		}
		addr := ap.Addr()
		if !addr.Is4() || addr.Zone() != "" || ap.Port() == 0 || ap.String() != raw {
			return out, fmt.Errorf("网关地址须为规范 IPv4:port：%q", raw)
		}
		if addr != loopback {
			return out, fmt.Errorf("演示模式仅允许 127.0.0.1 本地环回网关地址：%q", raw)
		}
		if _, dup := seen[ap]; dup {
			return out, fmt.Errorf("网关地址重复：%q", raw)
		}
		seen[ap] = struct{}{}
		out[i] = raw
	}
	return out, nil
}

type demoPortAllocator struct {
	next uint16
	used map[uint16]struct{}
}

func newDemoPortAllocator(addrs [3]string) (*demoPortAllocator, error) {
	used := make(map[uint16]struct{}, len(addrs)+32)
	for _, raw := range addrs {
		ap, err := netip.ParseAddrPort(raw)
		if err != nil {
			return nil, err
		}
		used[ap.Port()] = struct{}{}
	}
	return &demoPortAllocator{next: 19000, used: used}, nil
}

func (a *demoPortAllocator) nextPort() (uint16, error) {
	for range 65535 {
		if a.next == 0 {
			a.next = 1
		}
		p := a.next
		a.next++
		if _, taken := a.used[p]; !taken {
			a.used[p] = struct{}{}
			return p, nil
		}
	}
	return 0, errors.New("no available demo port")
}

func (a *demoPortAllocator) nextSet() ([5]uint16, error) {
	var ports [5]uint16
	for i := range ports {
		p, err := a.nextPort()
		if err != nil {
			return ports, err
		}
		ports[i] = p
	}
	return ports, nil
}

type demoGateRecord struct {
	boot     string
	node     string
	color    string
	grpcAddr string
	lease    int64
	ports    [5]uint16
}

func buildDiscoveryKV(rec demoGateRecord, rev int64) (*mvccpb.KeyValue, error) {
	inst := &registry.ServiceInstance{
		ID:      rec.boot,
		Name:    discoveryServiceName,
		Version: discoveryVersion,
		Metadata: map[string]string{
			profile.ServiceKey:   discoveryServiceName,
			profile.VersionKey:   discoveryVersion,
			profile.NodeKey:      rec.node,
			profile.ProfileKey:   discoveryProfile,
			profile.ColorKey:     rec.color,
			discoveryBootMetaKey: rec.boot,
		},
		Endpoints: []string{
			fmt.Sprintf("http://127.0.0.1:%d", rec.ports[0]),
			fmt.Sprintf("http://127.0.0.1:%d", rec.ports[1]),
			"grpc://" + rec.grpcAddr,
			fmt.Sprintf("tcp://127.0.0.1:%d", rec.ports[2]),
			fmt.Sprintf("ws://127.0.0.1:%d/ws", rec.ports[3]),
			fmt.Sprintf("kcp://127.0.0.1:%d", rec.ports[4]),
		},
	}
	raw, err := json.Marshal(inst)
	if err != nil {
		return nil, err
	}
	return &mvccpb.KeyValue{
		Key:            []byte(discoveryKeyPrefix + rec.boot),
		Value:          raw,
		Lease:          rec.lease,
		Version:        1,
		CreateRevision: rev,
		ModRevision:    rev,
	}, nil
}

type demoDiscoveryCatalog struct {
	other demoGateRecord
	gateA demoGateRecord
	gateB demoGateRecord
	gateC demoGateRecord
	gateD demoGateRecord
}

func newDemoDiscoveryCatalog(addrs [3]string) (demoDiscoveryCatalog, error) {
	alloc, err := newDemoPortAllocator(addrs)
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	otherGRPCPort, err := alloc.nextPort()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	otherPorts, err := alloc.nextSet()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	portsA, err := alloc.nextSet()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	portsB, err := alloc.nextSet()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	portsC, err := alloc.nextSet()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	portsD, err := alloc.nextSet()
	if err != nil {
		return demoDiscoveryCatalog{}, err
	}
	return demoDiscoveryCatalog{
		other: demoGateRecord{
			boot:     discoveryBootOther,
			node:     "gate-a",
			color:    discoveryOtherColor,
			grpcAddr: fmt.Sprintf("127.0.0.1:%d", otherGRPCPort),
			lease:    1001,
			ports:    otherPorts,
		},
		gateA: demoGateRecord{
			boot:     discoveryBootA,
			node:     "gate-a",
			color:    downlinkColor,
			grpcAddr: addrs[0],
			lease:    1002,
			ports:    portsA,
		},
		gateB: demoGateRecord{
			boot:     discoveryBootB,
			node:     "gate-b",
			color:    downlinkColor,
			grpcAddr: addrs[1],
			lease:    1003,
			ports:    portsB,
		},
		gateC: demoGateRecord{
			boot:     discoveryBootC,
			node:     "gate-c",
			color:    downlinkColor,
			grpcAddr: addrs[0],
			lease:    1004,
			ports:    portsC,
		},
		gateD: demoGateRecord{
			boot:     discoveryBootD,
			node:     "gate-d",
			color:    downlinkColor,
			grpcAddr: addrs[2],
			lease:    1005,
			ports:    portsD,
		},
	}, nil
}

type demoDiscoverySource struct {
	mu    sync.Mutex
	rev   int64
	kvs   []*mvccpb.KeyValue
	err   error
	calls int
}

func (s *demoDiscoverySource) setSnapshot(records ...demoGateRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rev := s.rev + 1
	kvs := make([]*mvccpb.KeyValue, 0, len(records))
	for _, rec := range records {
		kv, err := buildDiscoveryKV(rec, rev)
		if err != nil {
			return err
		}
		kvs = append(kvs, kv)
	}
	slices.SortFunc(kvs, func(a, b *mvccpb.KeyValue) int {
		return cmp.Compare(string(a.Key), string(b.Key))
	})
	s.rev = rev
	s.kvs = kvs
	s.err = nil
	return nil
}

func (s *demoDiscoverySource) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rev++
	s.kvs = nil
	s.err = err
}

func (s *demoDiscoverySource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *demoDiscoverySource) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	op := clientv3.OpGet(key, opts...)
	wantEnd := clientv3.GetPrefixRangeEnd(discoveryKeyPrefix)
	if key != discoveryKeyPrefix || !bytes.Equal(op.RangeBytes(), []byte(wantEnd)) {
		return nil, fmt.Errorf("unexpected discovery snapshot query key=%q", key)
	}

	s.mu.Lock()
	s.calls++
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return nil, err
	}
	rev := s.rev
	total := int64(len(s.kvs))
	limit := op.Limit()
	n := len(s.kvs)
	more := false
	if limit > 0 && int64(n) > limit {
		n = int(limit)
		more = true
	}
	out := make([]*mvccpb.KeyValue, n)
	for i := range n {
		kv := s.kvs[i]
		out[i] = &mvccpb.KeyValue{
			Key:            bytes.Clone(kv.Key),
			Value:          bytes.Clone(kv.Value),
			Lease:          kv.Lease,
			Version:        kv.Version,
			CreateRevision: kv.CreateRevision,
			ModRevision:    kv.ModRevision,
		}
	}
	s.mu.Unlock()

	return &clientv3.GetResponse{
		Header: &etcdserverpb.ResponseHeader{Revision: rev},
		Kvs:    out,
		More:   more,
		Count:  total,
	}, nil
}

type discoveryBatchSpec struct {
	round         int
	text          string
	records       []demoGateRecord
	sourceErr     error
	want          []downlink.Status
	expectErr     bool
	expectUnavail bool
}

func discoveryBatches(cat demoDiscoveryCatalog) []discoveryBatchSpec {
	return []discoveryBatchSpec{
		{
			round:   1,
			text:    "发现1",
			records: []demoGateRecord{cat.other, cat.gateA},
			want:    []downlink.Status{downlink.StatusQueued},
		},
		{
			round:   2,
			text:    "发现2",
			records: []demoGateRecord{cat.other, cat.gateA, cat.gateB},
			want:    []downlink.Status{downlink.StatusQueued, downlink.StatusQueued},
		},
		{
			round:   3,
			text:    "发现3",
			records: []demoGateRecord{cat.other, cat.gateB},
			want:    []downlink.Status{downlink.StatusQueued},
		},
		{
			round:         4,
			text:          "发现4",
			records:       []demoGateRecord{cat.other},
			expectErr:     true,
			expectUnavail: true,
		},
		{
			round:     5,
			text:      "发现5",
			records:   []demoGateRecord{cat.other, cat.gateC, cat.gateD},
			want:      []downlink.Status{downlink.StatusQueued, downlink.StatusUnknown},
			expectErr: true,
		},
		{
			round:         6,
			text:          "发现6",
			sourceErr:     errDiscoverySourceUnavailable,
			expectErr:     true,
			expectUnavail: true,
		},
		{
			round:   7,
			text:    "发现7",
			records: []demoGateRecord{cat.other, cat.gateC},
			want:    []downlink.Status{downlink.StatusQueued},
		},
	}
}

func verifyDiscoveryResult(spec discoveryBatchSpec, report downlink.Report, rpcErr error) error {
	switch {
	case spec.expectUnavail:
		if rpcErr == nil {
			return fmt.Errorf("第 %d 批预期发现不可用错误，实际成功，结果 %v", spec.round, report.Results)
		}
		if !errors.Is(rpcErr, downlink.ErrUnavailable) {
			return fmt.Errorf("第 %d 批预期 ErrUnavailable，实际错误：%w", spec.round, rpcErr)
		}
		if len(report.Results) != 0 {
			return fmt.Errorf("第 %d 批预期无有效每网关回执，实际 %v", spec.round, report.Results)
		}
		return nil
	case spec.expectErr:
		if rpcErr == nil {
			return fmt.Errorf("第 %d 批预期部分失败错误，实际成功，结果 %v", spec.round, report.Results)
		}
		if errors.Is(rpcErr, downlink.ErrUnavailable) {
			return fmt.Errorf("第 %d 批未获取有效每网关回执：%w", spec.round, rpcErr)
		}
	case rpcErr != nil:
		return fmt.Errorf("第 %d 批动态发现广播失败（结果 %v）：%w", spec.round, report.Results, rpcErr)
	}
	if !slices.Equal(report.Results, spec.want) {
		return fmt.Errorf("第 %d 批每网关回执不符：实际 %v，预期 %v", spec.round, report.Results, spec.want)
	}
	return nil
}

func runDownlinkDiscovery(ctx context.Context, rawArgs []string, out io.Writer) error {
	addrs, err := parseLoopbackDiscoveryGates(rawArgs)
	if err != nil {
		return err
	}
	if err := executeDownlinkDiscovery(ctx, addrs); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, discoverySuccessMarker)
	return err
}

func executeDownlinkDiscovery(ctx context.Context, addrs [3]string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	cat, err := newDemoDiscoveryCatalog(addrs)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()

	src := new(demoDiscoverySource)
	dispatcher, closeDispatcher, err := data.NewDiscoveryGateDispatcher(src, discoveryProfile, downlinkColor, false, discoverySIDInt)
	if err != nil {
		return err
	}
	defer closeDispatcher()

	discard := slog.New(slog.DiscardHandler)
	pub := domain.NewPubDomain(nil, nil, dispatcher, discard)
	svc := service.NewBroadcasterService(biz.NewBroadcasterUsecase(pub, discard), discard)

	callers, err := server.ParseCallers("127.0.0.1")
	if err != nil {
		return err
	}
	node := new(demoNode)
	gate := admission.New(node)
	refreshAdmission := func() error {
		gate.Refresh(runCtx, func(context.Context) error { return nil })
		if !gate.Ready() {
			return errors.New("广播服务未就绪")
		}
		return nil
	}
	if err := refreshAdmission(); err != nil {
		return err
	}

	cfg := &conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	gs := server.NewGRPCServer(cfg, discard, svc, gate, callers)
	rpcAddr, err := gs.Endpoint()
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- gs.Start(runCtx) }()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		err = errors.Join(err, gs.Stop(stopCtx), <-done)
	}()

	d := staticDiscovery{instance: &registry.ServiceInstance{
		Name:      downlinkServiceName,
		Metadata:  map[string]string{profile.ColorKey: downlinkColor},
		Endpoints: []string{"grpc://" + rpcAddr.Host},
	}}
	conn, err := broadcasterclient.NewConn(discard, nil, d)
	if err != nil {
		return err
	}
	defer func() {
		if cc, ok := conn.ClientConnInterface.(*grpc.ClientConn); ok {
			err = errors.Join(err, cc.Close())
		}
	}()

	pubClient := broadcasterclient.NewPublisher(conn)
	callCtx := xcontext.AppendToServerContext(runCtx, xcontext.CtxColor, downlinkColor, xcontext.CtxSID, downlinkSID)

	for _, batch := range discoveryBatches(cat) {
		if err := runCtx.Err(); err != nil {
			return err
		}
		if batch.sourceErr != nil {
			src.setError(batch.sourceErr)
		} else if err := src.setSnapshot(batch.records...); err != nil {
			return err
		}
		if err := refreshAdmission(); err != nil {
			return err
		}
		prevCalls := src.callCount()
		bodies := []*push.PushBody{{
			Mod:         downlink.AnnouncementMod,
			Seq:         downlink.AnnouncementSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(batch.text),
		}}
		report, rpcErr := pubClient.BroadcastWithReport(callCtx, bodies)
		if err := verifyDiscoveryResult(batch, report, rpcErr); err != nil {
			return err
		}
		if got := src.callCount(); got != prevCalls+1 {
			return fmt.Errorf("第 %d 批预期读取 1 次发现快照，实际 %d 次", batch.round, got-prevCalls)
		}
	}
	return runCtx.Err()
}
