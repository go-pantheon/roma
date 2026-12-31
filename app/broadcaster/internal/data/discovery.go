package data

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

const (
	gateServiceName         = "janus.gate.interface"
	gateDiscoveryPrefix     = "/microservices/" + gateServiceName + "/"
	gateBootMetadataKey     = "pantheon.boot"
	defaultDiscoveryTimeout = 1 * time.Second
)

var (
	// ErrDiscoveryDomainMismatch indicates a broadcast request whose color or
	// multi-SID target does not match the discovery dispatcher's fixed domain.
	ErrDiscoveryDomainMismatch = errors.New("gate discovery domain mismatch")
	// ErrDiscoverySnapshot indicates a failed, empty, corrupt, conflicting, or
	// oversized gate discovery snapshot.
	ErrDiscoverySnapshot = errors.New("gate discovery snapshot unavailable")

	gateBootPattern         = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	gateDeploymentIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// ValidateDiscoveryProfile checks whether prof matches Janus deploymentID rules.
func ValidateDiscoveryProfile(prof string) bool {
	return gateDeploymentIDPattern.MatchString(prof)
}

// GateSnapshotSource is satisfied by *clientv3.Client for bounded consistent
// prefix reads of /microservices/janus.gate.interface/.
type GateSnapshotSource interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
}

var _ GateSnapshotSource = (*clientv3.Client)(nil)

type pooledGateConn struct {
	addr string
	cc   *grpc.ClientConn
}

type gateDiscovery struct {
	src      GateSnapshotSource
	profile  string
	color    string
	multiSID bool
	sid      int64
	maxGates int
	timeout  time.Duration
	dialOpts []grpc.DialOption

	poolMu sync.Mutex
	pool   map[string]pooledGateConn
}

func (g *gateDiscovery) effectiveMaxGates() int {
	if g.maxGates >= 1 && g.maxGates <= downlink.HardMaxGates {
		return g.maxGates
	}
	return downlink.MaxGates
}

func (g *gateDiscovery) closePool() {
	g.poolMu.Lock()
	conns := g.pool
	g.pool = make(map[string]pooledGateConn)
	g.poolMu.Unlock()
	for _, entry := range conns {
		if entry.cc != nil {
			_ = entry.cc.Close()
		}
	}
}

type discoveredGate struct {
	boot     string
	node     string
	grpcAddr string
}

// NewDiscoveryGateDispatcher constructs a GateDispatcher that reads one bounded,
// consistent etcd prefix snapshot per Broadcast batch, reuses direct gRPC
// connections keyed by pantheon.boot (closing removed/replaced boots), and
// pushes once concurrently with no retry.
func NewDiscoveryGateDispatcher(src GateSnapshotSource, prof, color string, multiSID bool, sid int64) (*GateDispatcher, func(), error) {
	if isNilSnapshotSource(src) {
		return nil, nil, errors.New("gate snapshot source is required")
	}
	if !ValidateDiscoveryProfile(prof) {
		return nil, nil, errors.New("invalid discovery profile")
	}
	if !downlink.ValidateColor(color) {
		return nil, nil, errors.New("invalid discovery color")
	}
	if multiSID {
		if !downlink.ValidateSID(sid) {
			return nil, nil, errors.New("invalid discovery sid")
		}
	} else if sid < 0 {
		return nil, nil, errors.New("invalid discovery sid")
	}

	disc := &gateDiscovery{
		src:      src,
		profile:  prof,
		color:    color,
		multiSID: multiSID,
		sid:      sid,
		maxGates: downlink.MaxGates,
		timeout:  defaultDiscoveryTimeout,
		pool:     make(map[string]pooledGateConn),
	}
	d := &GateDispatcher{
		timeout:   downlink.DefaultGateTimeout,
		discovery: disc,
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			d.closed.Store(true)
			disc.closePool()
		})
	}
	return d, cleanup, nil
}

// SetMaxGates overrides the bounded discovered-gate limit (1..downlink.HardMaxGates).
func (d *GateDispatcher) SetMaxGates(limit int) error {
	if d == nil || d.discovery == nil {
		return errors.New("discovery dispatcher is not configured")
	}
	if limit < 1 || limit > downlink.HardMaxGates {
		return fmt.Errorf("max gates %d out of range 1..%d", limit, downlink.HardMaxGates)
	}
	d.discovery.maxGates = limit
	return nil
}

// NewGateDispatcherForBroadcaster wires static, discovery, or legacy Redis mode
// for the formal Broadcaster server using the existing etcd client and scope.
func NewGateDispatcherForBroadcaster(client *clientv3.Client, label *conf.Label, scope core.Scope) (*GateDispatcher, func(), error) {
	cfg, err := downlink.LoadBroadcastConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	switch cfg.Mode {
	case downlink.BroadcastModeRedis:
		return nil, func() {}, nil
	case downlink.BroadcastModeStatic:
		return NewGateDispatcher(cfg.Gates)
	case downlink.BroadcastModeDiscovery:
		if label == nil {
			return nil, nil, errors.New("missing broadcaster label")
		}
		if err := scope.Validate(); err != nil {
			return nil, nil, err
		}
		d, cleanup, err := NewDiscoveryGateDispatcher(client, label.GetProfile(), label.GetColor(), scope.MultiSID, scope.SID.Int64())
		if err != nil {
			return nil, nil, err
		}
		if err := d.SetMaxGates(cfg.MaxGates); err != nil {
			cleanup()
			return nil, nil, err
		}
		return d, cleanup, nil
	default:
		return nil, nil, errors.New("unsupported broadcast mode")
	}
}

func isNilSnapshotSource(src GateSnapshotSource) bool {
	if src == nil {
		return true
	}
	c, ok := src.(*clientv3.Client)
	return ok && c == nil
}

// SetDiscoveryTimeout overrides the bounded etcd snapshot read timeout (for tests).
func (d *GateDispatcher) SetDiscoveryTimeout(timeout time.Duration) {
	if d != nil && d.discovery != nil && timeout > 0 {
		d.discovery.timeout = timeout
	}
}

// SetDialOptions configures additional gRPC dial options for per-batch discovery dials (for tests).
func (d *GateDispatcher) SetDialOptions(opts ...grpc.DialOption) {
	if d != nil && d.discovery != nil {
		d.discovery.dialOpts = append([]grpc.DialOption(nil), opts...)
	}
}

func (d *GateDispatcher) broadcastDiscovery(ctx context.Context, color string, sid int64, body *v1.PushBody) (downlink.Report, error) {
	disc := d.discovery
	if d.closed.Load() {
		return downlink.Report{}, fmt.Errorf("%w: dispatcher closed", ErrDiscoverySnapshot)
	}
	if color != disc.color {
		return downlink.Report{}, fmt.Errorf("%w: color mismatch", ErrDiscoveryDomainMismatch)
	}
	if !downlink.ValidateSID(sid) {
		return downlink.Report{}, fmt.Errorf("%w: invalid sid", ErrDiscoveryDomainMismatch)
	}
	if disc.multiSID && sid != disc.sid {
		return downlink.Report{}, fmt.Errorf("%w: sid mismatch", ErrDiscoveryDomainMismatch)
	}
	if err := ctx.Err(); err != nil {
		return downlink.Report{}, err
	}

	targets, err := disc.snapshot(ctx)
	if err != nil {
		return downlink.Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return downlink.Report{}, err
	}

	return d.fanoutPooled(ctx, targets, color, sid, body), nil
}

func (d *GateDispatcher) fanoutPooled(ctx context.Context, targets []discoveredGate, color string, sid int64, body *v1.PushBody) downlink.Report {
	disc := d.discovery
	timeout := d.timeout
	if timeout <= 0 {
		timeout = downlink.DefaultGateTimeout
	}
	dialOpts := disc.dialOpts
	conns := make([]*grpc.ClientConn, len(targets))
	results := make([]downlink.Status, len(targets))
	liveBoots := make(map[string]struct{}, len(targets))
	var toClose []*grpc.ClientConn

	disc.poolMu.Lock()
	if d.closed.Load() {
		disc.poolMu.Unlock()
		for i := range results {
			results[i] = downlink.StatusUnknown
		}
		return downlink.Report{Results: results}
	}
	if disc.pool == nil {
		disc.pool = make(map[string]pooledGateConn)
	}
	for i, target := range targets {
		liveBoots[target.boot] = struct{}{}
		if entry, ok := disc.pool[target.boot]; ok && entry.addr == target.grpcAddr && entry.cc != nil {
			conns[i] = entry.cc
			continue
		} else if ok && entry.cc != nil {
			toClose = append(toClose, entry.cc)
			delete(disc.pool, target.boot)
		}
		cc, err := downlink.DialGate(target.grpcAddr, dialOpts...)
		if err != nil {
			results[i] = downlink.StatusUnknown
			continue
		}
		disc.pool[target.boot] = pooledGateConn{addr: target.grpcAddr, cc: cc}
		conns[i] = cc
	}
	for boot, entry := range disc.pool {
		if _, keep := liveBoots[boot]; !keep {
			if entry.cc != nil {
				toClose = append(toClose, entry.cc)
			}
			delete(disc.pool, boot)
		}
	}
	disc.poolMu.Unlock()

	for _, cc := range toClose {
		_ = cc.Close()
	}

	var wg sync.WaitGroup
	for i, cc := range conns {
		if cc == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, conn *grpc.ClientConn) {
			defer wg.Done()
			gateCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			results[idx] = downlink.PushGate(gateCtx, conn, color, sid, body)
		}(i, cc)
	}
	wg.Wait()
	return downlink.Report{Results: results}
}

func (g *gateDiscovery) snapshot(ctx context.Context) ([]discoveredGate, error) {
	timeout := g.timeout
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeout
	}
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := g.src.Get(readCtx, gateDiscoveryPrefix, clientv3.WithPrefix())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w", ErrDiscoverySnapshot, err)
	}
	if err := snapshotCtxErr(ctx, readCtx); err != nil {
		return nil, err
	}
	if resp == nil || resp.More {
		return nil, fmt.Errorf("%w: incomplete snapshot response", ErrDiscoverySnapshot)
	}

	var (
		matched   = make([]discoveredGate, 0, len(resp.Kvs))
		seenBoots = make(map[string]struct{}, len(resp.Kvs))
		seenNodes = make(map[string]struct{}, len(resp.Kvs))
		seenAddrs = make(map[string]struct{}, len(resp.Kvs))
	)
	for _, kv := range resp.Kvs {
		gate, ok, err := g.parseGateKV(kv)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDiscoverySnapshot, err)
		}
		if !ok {
			continue
		}
		if err := recordUniqueGate(gate, seenBoots, seenNodes, seenAddrs); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDiscoverySnapshot, err)
		}
		matched = append(matched, gate)
		limit := g.effectiveMaxGates()
		if len(matched) > limit {
			return nil, fmt.Errorf("%w: exceeds max %d gates", ErrDiscoverySnapshot, limit)
		}
	}
	if err := snapshotCtxErr(ctx, readCtx); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("%w: no matching gates", ErrDiscoverySnapshot)
	}
	slices.SortFunc(matched, func(a, b discoveredGate) int {
		return cmp.Compare(a.boot, b.boot)
	})
	return matched, nil
}

func snapshotCtxErr(parentCtx, readCtx context.Context) error {
	if err := parentCtx.Err(); err != nil {
		return err
	}
	if err := readCtx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrDiscoverySnapshot, err)
	}
	return nil
}

func (g *gateDiscovery) parseGateKV(kv *mvccpb.KeyValue) (discoveredGate, bool, error) {
	if kv == nil || kv.Lease <= 0 {
		return discoveredGate{}, false, errors.New("invalid kv or lease")
	}
	// Isolate foreign (profile, color) registrations BEFORE strict parsing so
	// malformed records from another environment never block this broadcast.
	if isForeignGateEnvelope(kv.Value, g.profile, g.color) {
		return discoveredGate{}, false, nil
	}
	keyBoot, ok := parseGateKeyBoot(string(kv.Key))
	if !ok {
		return discoveredGate{}, false, errors.New("invalid gate key")
	}
	inst, err := decodeServiceInstance(kv.Value)
	if err != nil {
		return discoveredGate{}, false, err
	}
	if err := validateGateIdentity(inst, keyBoot); err != nil {
		return discoveredGate{}, false, err
	}
	if inst.Metadata[profile.ProfileKey] != g.profile || inst.Metadata[profile.ColorKey] != g.color {
		return discoveredGate{}, false, nil
	}
	grpcAddr, err := validateGateEndpoints(inst.Endpoints)
	if err != nil {
		return discoveredGate{}, false, err
	}
	return discoveredGate{
		boot:     inst.ID,
		node:     inst.Metadata[profile.NodeKey],
		grpcAddr: grpcAddr,
	}, true, nil
}

func recordUniqueGate(gate discoveredGate, seenBoots, seenNodes, seenAddrs map[string]struct{}) error {
	if _, dup := seenBoots[gate.boot]; dup {
		return errors.New("duplicate boot")
	}
	if _, dup := seenNodes[gate.node]; dup {
		return errors.New("duplicate node")
	}
	if _, dup := seenAddrs[gate.grpcAddr]; dup {
		return errors.New("duplicate grpc endpoint")
	}
	seenBoots[gate.boot] = struct{}{}
	seenNodes[gate.node] = struct{}{}
	seenAddrs[gate.grpcAddr] = struct{}{}
	return nil
}

func isForeignGateEnvelope(raw []byte, wantProfile, wantColor string) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.Count(raw, []byte(`"profile"`)) != 1 || bytes.Count(raw, []byte(`"color"`)) != 1 {
		return false
	}
	var env struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Metadata == nil {
		return false
	}
	prof, hasProf := env.Metadata[profile.ProfileKey]
	col, hasCol := env.Metadata[profile.ColorKey]
	if !hasProf || !hasCol {
		return false
	}
	return prof != wantProfile || col != wantColor
}

func parseGateKeyBoot(key string) (string, bool) {
	boot, ok := strings.CutPrefix(key, gateDiscoveryPrefix)
	if !ok || !gateBootPattern.MatchString(boot) {
		return "", false
	}
	return boot, true
}

func decodeServiceInstance(raw []byte) (*registry.ServiceInstance, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty service instance value")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := expectJSONDelim(dec, '{'); err != nil {
		return nil, err
	}
	var (
		inst registry.ServiceInstance
		seen = make(map[string]struct{}, 5)
	)
	for dec.More() {
		key, err := decodeJSONString(dec)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[key]; dup {
			return nil, errors.New("duplicate service instance field")
		}
		seen[key] = struct{}{}
		if err := decodeServiceInstanceField(dec, key, &inst); err != nil {
			return nil, err
		}
	}
	if err := expectJSONDelim(dec, '}'); err != nil {
		return nil, err
	}
	if len(seen) != 5 {
		return nil, errors.New("incomplete service instance fields")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data in service instance")
	}
	return &inst, nil
}

func decodeServiceInstanceField(dec *json.Decoder, key string, inst *registry.ServiceInstance) error {
	var err error
	switch key {
	case "id":
		inst.ID, err = decodeJSONString(dec)
	case "name":
		inst.Name, err = decodeJSONString(dec)
	case "version":
		inst.Version, err = decodeJSONString(dec)
	case "metadata":
		inst.Metadata, err = decodeStrictStringMap(dec)
	case "endpoints":
		inst.Endpoints, err = decodeStrictStringSlice(dec)
	default:
		return errors.New("unknown or non-canonical service instance field")
	}
	return err
}

func decodeStrictStringMap(dec *json.Decoder) (map[string]string, error) {
	if err := expectJSONDelim(dec, '{'); err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for dec.More() {
		key, err := decodeJSONString(dec)
		if err != nil {
			return nil, err
		}
		if _, dup := out[key]; dup {
			return nil, errors.New("duplicate metadata key")
		}
		val, err := decodeJSONString(dec)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
	if err := expectJSONDelim(dec, '}'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeStrictStringSlice(dec *json.Decoder) ([]string, error) {
	if err := expectJSONDelim(dec, '['); err != nil {
		return nil, err
	}
	var out []string
	for dec.More() {
		item, err := decodeJSONString(dec)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := expectJSONDelim(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeJSONString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected json string")
	}
	return s, nil
}

func expectJSONDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != want {
		return errors.New("unexpected json delimiter")
	}
	return nil
}

func validateGateIdentity(inst *registry.ServiceInstance, keyBoot string) error {
	if inst == nil || inst.ID != keyBoot || inst.Name != gateServiceName {
		return errors.New("invalid gate instance identity")
	}
	if !gateDeploymentIDPattern.MatchString(inst.Version) {
		return errors.New("invalid gate version")
	}
	md := inst.Metadata
	if len(md) != 6 {
		return errors.New("invalid gate metadata count")
	}
	svcVal, okSvc := md[profile.ServiceKey]
	verVal, okVer := md[profile.VersionKey]
	profVal, okProf := md[profile.ProfileKey]
	colorVal, okColor := md[profile.ColorKey]
	nodeVal, okNode := md[profile.NodeKey]
	bootVal, okBoot := md[gateBootMetadataKey]
	if !okSvc || !okVer || !okProf || !okColor || !okNode || !okBoot {
		return errors.New("missing required gate metadata key")
	}
	if svcVal != gateServiceName || verVal != inst.Version || bootVal != inst.ID {
		return errors.New("gate metadata identity mismatch")
	}
	if !gateDeploymentIDPattern.MatchString(profVal) {
		return errors.New("invalid gate metadata profile")
	}
	if !downlink.ValidateColor(colorVal) {
		return errors.New("invalid gate metadata color")
	}
	if !gateDeploymentIDPattern.MatchString(nodeVal) {
		return errors.New("invalid gate metadata node")
	}
	return nil
}

type gateEndpointCounts struct {
	httpCnt  int
	grpcCnt  int
	tcpCnt   int
	wsCnt    int
	kcpCnt   int
	grpcAddr string
}

func validateGateEndpoints(endpoints []string) (string, error) {
	if len(endpoints) != 6 {
		return "", errors.New("gate instance must advertise exactly 6 endpoints")
	}
	var (
		hostIP netip.Addr
		counts gateEndpointCounts
		ports  = make(map[uint16]struct{}, 6)
	)
	for _, raw := range endpoints {
		ap, scheme, err := parseGateEndpointURL(raw)
		if err != nil {
			return "", err
		}
		if !hostIP.IsValid() {
			hostIP = ap.Addr()
		} else if ap.Addr() != hostIP {
			return "", errors.New("gate endpoints must share one host IP")
		}
		if _, dup := ports[ap.Port()]; dup {
			return "", errors.New("duplicate gate endpoint port")
		}
		ports[ap.Port()] = struct{}{}
		if err := classifyGateEndpoint(scheme, ap, &counts); err != nil {
			return "", err
		}
	}
	if counts.httpCnt != 2 || counts.grpcCnt != 1 || counts.tcpCnt != 1 || counts.wsCnt != 1 || counts.kcpCnt != 1 || counts.grpcAddr == "" {
		return "", errors.New("incomplete gate endpoint set")
	}
	return counts.grpcAddr, nil
}

func classifyGateEndpoint(scheme string, ap netip.AddrPort, counts *gateEndpointCounts) error {
	switch scheme {
	case "http":
		counts.httpCnt++
	case "grpc":
		if _, err := downlink.ParseGates(ap.String()); err != nil {
			return err
		}
		counts.grpcAddr = ap.String()
		counts.grpcCnt++
	case "tcp":
		counts.tcpCnt++
	case "ws":
		counts.wsCnt++
	case "kcp":
		counts.kcpCnt++
	default:
		return errors.New("unsupported gate endpoint scheme")
	}
	return nil
}

func parseGateEndpointURL(raw string) (netip.AddrPort, string, error) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return netip.AddrPort{}, "", errors.New("malformed gate endpoint url")
	}
	hostPort := rest
	switch scheme {
	case "http", "grpc", "tcp", "kcp":
	case "ws":
		var hasWS bool
		hostPort, hasWS = strings.CutSuffix(rest, "/ws")
		if !hasWS {
			return netip.AddrPort{}, "", errors.New("ws endpoint must use /ws path")
		}
	default:
		return netip.AddrPort{}, "", errors.New("unsupported gate endpoint scheme")
	}
	ap, err := netip.ParseAddrPort(hostPort)
	if err != nil || ap.String() != hostPort || ap.Port() == 0 {
		return netip.AddrPort{}, "", errors.New("invalid gate endpoint host port")
	}
	addr := ap.Addr()
	if !addr.Is4() || addr.Zone() != "" || (!addr.IsGlobalUnicast() && !addr.IsLoopback()) {
		return netip.AddrPort{}, "", errors.New("invalid gate endpoint ipv4 address")
	}
	wantRaw := scheme + "://" + ap.String()
	if scheme == "ws" {
		wantRaw += "/ws"
	}
	if raw != wantRaw {
		return netip.AddrPort{}, "", errors.New("non-canonical gate endpoint url")
	}
	return ap, scheme, nil
}
