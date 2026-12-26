package admission

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/require"
)

func TestHealthAddress(t *testing.T) {
	const (
		ip     = "10.42.0.2"
		listen = "0.0.0.0:8000"
		web    = ip + ":8100"
		rpc    = ip + ":9100"
	)
	t.Setenv("PANTHEON_NODE", "slot")
	for _, tc := range []struct{ name, pod, svc, node, health, web, rpc string }{
		{"empty", "", "roma.room.service", "slot", listen, web, rpc},
		{"host", "localhost", "roma.room.service", "slot", listen, web, rpc},
		{"any", "0.0.0.0", "roma.room.service", "slot", listen, "0.0.0.0:8100", "0.0.0.0:9100"},
		{"loopback", "127.0.0.1", "roma.room.service", "slot", listen, "127.0.0.1:8100", "127.0.0.1:9100"},
		{"role", ip, "roma.player.service", "slot", listen, web, rpc},
		{"node", ip, "roma.room.service", "other", listen, web, rpc},
		{"port", ip, "roma.room.service", "slot", "0.0.0.0:0", web, rpc},
		{"listener", ip, "roma.room.service", "slot", "127.0.0.1:8000", web, rpc},
		{"web port", ip, "roma.room.service", "slot", listen, rpc, rpc},
		{"rpc port", ip, "roma.room.service", "slot", listen, web, web},
		{"web IP", ip, "roma.room.service", "slot", listen, "10.42.0.3:8100", rpc},
		{"rpc IP", ip, "roma.room.service", "slot", listen, web, "10.42.0.3:9100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PANTHEON_POD_IP", tc.pod)
			s, err := NewHealthServer("roma.room.service", tc.svc, tc.node, tc.health, tc.web, tc.rpc)
			require.Error(t, err)
			require.Nil(t, s)
		})
	}
}

func TestHealthBinding(t *testing.T) {
	t.Setenv("PANTHEON_NODE", "slot")

	for _, role := range []string{"roma.room.service", "roma.player.service"} {
		t.Run(role, func(t *testing.T) {
			t.Setenv("PANTHEON_POD_IP", "10.42.0.2")
			s, err := NewHealthServer(role, role, "slot", "0.0.0.0:8000", "10.42.0.2:8100", "10.42.0.2:9100")
			require.NoError(t, err)
			// Keep the actual transport confined to a private, ephemeral loopback port.
			lis := healthListener(t)
			blocked, err := NewHealthServer(role, role, "slot", "0.0.0.0:8000", "10.42.0.2:8100", "10.42.0.2:9100")
			require.NoError(t, err)
			khttp.Address(lis.Addr().String())(blocked.Server)
			ep, err := blocked.Endpoint()
			require.Error(t, err)
			require.Nil(t, ep)
			khttp.Listener(lis)(s.Server)
			g := New(new(testNode))
			s.HandleFunc("/readyz", g.ReadyHTTP)
			ep, err = s.Endpoint()
			require.NoError(t, err)
			require.Equal(t, "http://10.42.0.2:8000", ep.String())
			require.True(t, validEndpoints([]string{ep.String(), "http://10.42.0.2:8100", "grpc://10.42.0.2:9100"}))
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.Start(ctx) }()
			client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			for path, code := range map[string]int{"/health": 200, "/readyz": 503} {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+lis.Addr().String()+path, nil)
				require.NoError(t, err)
				res, err := client.Do(req)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				require.Equal(t, code, res.StatusCode)
			}
			require.NoError(t, s.Stop(ctx))
			require.NoError(t, <-done)
		})
	}
}

func TestHealthStandalone(t *testing.T) {
	for _, key := range []string{"PANTHEON_POD_IP", "PANTHEON_NODE"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	s, err := NewHealthServer("roma.room.service", "local", "", "127.0.0.1:0", "", "")
	require.NoError(t, err)
	lis := healthListener(t)
	khttp.Listener(lis)(s.Server)
	ep, err := s.Endpoint()
	require.NoError(t, err)
	require.Equal(t, "http://"+lis.Addr().String(), ep.String())
	t.Setenv("PANTHEON_NODE", "slot")
	_, err = NewHealthServer("roma.room.service", "roma.room.service", "slot", "0.0.0.0:8000", "10.42.0.2:8100", "10.42.0.2:9100")
	require.Error(t, err)
}

func healthListener(t *testing.T) net.Listener {
	t.Helper()
	lis, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := lis.Close(); !errors.Is(err, net.ErrClosed) {
			require.NoError(t, err)
		}
	})
	return lis
}
