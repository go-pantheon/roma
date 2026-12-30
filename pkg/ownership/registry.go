package ownership

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// EtcdClusterIDEnv configures the expected positive decimal uint64 etcd cluster ID
// shared across Roma services. Required for multi-endpoint registries.
const EtcdClusterIDEnv = "PANTHEON_ETCD_CLUSTER_ID"

const (
	maxRegistryEndpoints = 16
	registryDialTimeout  = 3 * time.Second
)

var etcdDNSLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// RegistryConfig pins the validated etcd endpoints and optional cluster identity.
type RegistryConfig struct {
	Endpoints    []string
	ClusterID    uint64
	HasClusterID bool
}

var (
	registryBindingsMu sync.RWMutex
	registryBindings   = make(map[*clientv3.Client]RegistryConfig)
)

func bindRegistryConfig(c *clientv3.Client, cfg RegistryConfig) {
	if c == nil {
		return
	}
	registryBindingsMu.Lock()
	registryBindings[c] = RegistryConfig{
		Endpoints:    slices.Clone(cfg.Endpoints),
		ClusterID:    cfg.ClusterID,
		HasClusterID: cfg.HasClusterID,
	}
	registryBindingsMu.Unlock()
}

func unbindRegistryConfig(c *clientv3.Client) {
	if c == nil {
		return
	}
	registryBindingsMu.Lock()
	delete(registryBindings, c)
	registryBindingsMu.Unlock()
}

func lookupRegistryConfig(c *clientv3.Client) (RegistryConfig, bool) {
	if c == nil {
		return RegistryConfig{}, false
	}
	registryBindingsMu.RLock()
	cfg, ok := registryBindings[c]
	registryBindingsMu.RUnlock()
	if !ok {
		return RegistryConfig{}, false
	}
	cfg.Endpoints = slices.Clone(cfg.Endpoints)
	return cfg, true
}

// ParseRegistryEnv parses endpoints using the process PANTHEON_ETCD_CLUSTER_ID variable.
func ParseRegistryEnv(endpoints []string) (RegistryConfig, error) {
	raw, set := os.LookupEnv(EtcdClusterIDEnv)
	return ParseRegistryConfig(endpoints, raw, set)
}

// ParseRegistryConfig validates etcd endpoints and the optional cluster ID.
// When clusterIDSet is false, legacy single-endpoint mode is preserved and multiple
// endpoints are rejected. When clusterIDSet is true, clusterID must be a canonical
// positive decimal uint64 (no leading zeros, explicit empty rejected) and all 1..16
// endpoints must satisfy the Janus host:port and deduplication rules.
func ParseRegistryConfig(endpoints []string, clusterID string, clusterIDSet bool) (RegistryConfig, error) {
	if !clusterIDSet {
		if len(endpoints) == 0 {
			return RegistryConfig{}, errors.New("expected one etcd endpoint")
		}
		if len(endpoints) > 1 {
			return RegistryConfig{}, fmt.Errorf("%s is required for multiple etcd endpoints", EtcdClusterIDEnv)
		}
		if strings.TrimSpace(endpoints[0]) == "" {
			return RegistryConfig{}, errors.New("expected non-empty etcd endpoint")
		}
		return RegistryConfig{Endpoints: []string{endpoints[0]}}, nil
	}

	id, err := parseClusterID(clusterID)
	if err != nil {
		return RegistryConfig{}, err
	}
	if len(endpoints) == 0 || len(endpoints) > maxRegistryEndpoints {
		return RegistryConfig{}, errors.New("expected 1 to 16 etcd endpoints")
	}
	for i, ep := range endpoints {
		if !validEtcdEndpoint(ep) || slices.Contains(endpoints[:i], ep) {
			return RegistryConfig{}, fmt.Errorf("invalid or duplicate etcd endpoint %d", i+1)
		}
	}
	return RegistryConfig{
		Endpoints:    slices.Clone(endpoints),
		ClusterID:    id,
		HasClusterID: true,
	}, nil
}

func parseClusterID(raw string) (uint64, error) {
	if raw == "" {
		return 0, fmt.Errorf("invalid %s: empty value", EtcdClusterIDEnv)
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != raw {
		return 0, fmt.Errorf("invalid %s", EtcdClusterIDEnv)
	}
	return id, nil
}

func deploymentIP(host string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(host)
	return ip, err == nil && ip.IsGlobalUnicast() && !ip.Is4In6() && ip.Zone() == "" && ip.String() == host
}

func validEtcdEndpoint(ep string) bool {
	host, port, err := net.SplitHostPort(ep)
	if err != nil || net.JoinHostPort(host, port) != ep {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return false
	}
	if _, ok := deploymentIP(host); ok {
		return true
	}
	// Never reinterpret an invalid or disallowed IPv4 literal as a DNS name.
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" || host == "localhost" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !etcdDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// NewRegistryClient validates endpoints and PANTHEON_ETCD_CLUSTER_ID, creates a
// non-retrying etcd client, and binds the validated cluster plan to the client
// for preflight enforcement in StartForSlot.
func NewRegistryClient(endpoints []string, username, password string) (*clientv3.Client, func() error, error) {
	cfg, err := ParseRegistryEnv(endpoints)
	if err != nil {
		return nil, nil, err
	}
	return NewRegistryClientWithConfig(cfg, username, password)
}

// NewRegistryClientWithConfig builds a validated etcd client with optional gRPC dial
// options (e.g. a dedicated test/demo dialer for loopback etcd mocks).
func NewRegistryClientWithConfig(cfg RegistryConfig, username, password string, dialOpts ...grpc.DialOption) (*clientv3.Client, func() error, error) {
	rawID := ""
	if cfg.HasClusterID && cfg.ClusterID > 0 {
		rawID = strconv.FormatUint(cfg.ClusterID, 10)
	}
	validated, err := ParseRegistryConfig(cfg.Endpoints, rawID, cfg.HasClusterID)
	if err != nil {
		return nil, nil, err
	}
	opts := make([]grpc.DialOption, 0, len(dialOpts)+1)
	opts = append(opts, grpc.WithDisableRetry())
	opts = append(opts, dialOpts...)
	client, err := clientv3.New(clientv3.Config{
		DialTimeout:     registryDialTimeout,
		MaxUnaryRetries: 1,
		DialOptions:     opts,
		Endpoints:       validated.Endpoints,
		Username:        username,
		Password:        password,
		Logger:          zap.NewNop(),
	})
	if err != nil {
		return nil, nil, err
	}
	bindRegistryConfig(client, validated)
	var once sync.Once
	var closeErr error
	cleanup := func() error {
		once.Do(func() {
			unbindRegistryConfig(client)
			closeErr = client.Close()
		})
		return closeErr
	}
	return client, cleanup, nil
}

func preflightCluster(c *clientv3.Client, plan RegistryConfig) error {
	if c == nil || !plan.HasClusterID || plan.ClusterID == 0 || len(plan.Endpoints) == 0 {
		return ErrFenced
	}
	conn := c.ActiveConnection()
	overall := max(2*rpcLimit, time.Duration(len(plan.Endpoints))*rpcLimit)
	preCtx, preCancel := context.WithTimeout(c.Ctx(), overall)
	defer preCancel()

	for i, ep := range plan.Endpoints {
		epCtx, cancel := context.WithTimeout(preCtx, rpcLimit)
		resp, err := c.Status(epCtx, ep)
		cancel()
		if err != nil {
			return fmt.Errorf("registry endpoint %d preflight failed: %w", i+1, err)
		}
		if resp == nil || resp.Header.GetClusterId() != plan.ClusterID {
			return fmt.Errorf("%w: registry endpoint %d cluster mismatch", ErrFenced, i+1)
		}
		if !slices.Equal(c.Endpoints(), plan.Endpoints) || c.ActiveConnection() != conn {
			return ErrFenced
		}
	}
	return nil
}
