package admission

import (
	"errors"
	"net/netip"
	"net/url"
	"os"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
)

// NewHealthServer pins discovery to the business IP in a deployed pod.
// Kratos Endpoint still binds the listener before returning the configured URL.
func NewHealthServer(expected, service, node, listen, web, rpc string) (*health.Server, error) {
	pod, deployed := os.LookupEnv("PANTHEON_POD_IP")
	slot, named := os.LookupEnv("PANTHEON_NODE")
	if !deployed && !named {
		return health.NewServer(listen), nil
	}
	ip, err := netip.ParseAddr(pod)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() ||
		service != expected || slot == "" || node != slot ||
		listen != "0.0.0.0:8000" || web != pod+":8100" || rpc != pod+":9100" {
		return nil, errors.New("invalid pod health endpoint or identity")
	}
	s := health.NewServer(listen)
	khttp.Endpoint(&url.URL{Scheme: "http", Host: pod + ":8000"})(s.Server)
	return s, nil
}
