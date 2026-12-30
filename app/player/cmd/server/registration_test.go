package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/internal/registrationtest"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

//nolint:paralleltest // mutates PANTHEON_MULTI_SID and global profile.SetGRPCEndpoint.
func TestPlayerNewAppActualMetadataWithRealRegistrar(t *testing.T) {
	runCase := func(t *testing.T, multiSID bool, sid startup.ServerID, mutate func(*registry.ServiceInstance), wantOK bool) {
		t.Helper()
		if multiSID {
			t.Setenv(startup.EnvMultiSID, "1")
		} else {
			t.Setenv(startup.EnvMultiSID, "")
			require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
		}

		etcd, dialOpt := registrationtest.StartEtcd(t, 88)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379"}, ClusterID: 88, HasClusterID: true}
		client, cleanupClient, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialOpt)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanupClient()) })

		label := &conf.Label{
			Service: "roma.player.service",
			Profile: "DEV",
			Color:   "blue",
			Version: "v0.0.1",
			Node:    "player-0",
		}
		node, stopNode, err := ownership.StartForSlot(client, label.Profile, label.Service, label.Color, label.Node)
		require.NoError(t, err)
		defer stopNode()

		gate := admission.New(node)
		realReg, stopReg, err := admission.NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, registrationtest.ControlDir(t, "r74-p-*"))
		require.NoError(t, err)
		defer stopReg()

		wrapper := registrationtest.NewInterceptRegistrar(realReg, mutate)
		manager, stopMgr := life.NewManager(slog.Default(), node, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) {
			return &shutdownPlayer{}, false, nil
		})
		defer func() { _ = stopMgr() }()

		healthSrv := &health.Server{
			Server: http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "127.0.0.1:8000"})),
		}
		httpSrv := http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "127.0.0.1:8100"}))
		grpcSrv := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"}))

		app, err := newApp(httpSrv, grpcSrv, healthSrv, label, wrapper, node, &core.Manager{Manager: manager}, gate, sid)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run() }()

		instKey := "/microservices/" + label.Service + "/" + node.BootID()
		if !wantOK {
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("expected real registrar rejection")
			}
			inst := wrapper.Registered()
			require.NotNil(t, inst)
			require.False(t, admission.ValidInstance(inst, node.BootID(), multiSID))
			_, published := etcd.Row(instKey)
			require.False(t, published)
			return
		}

		require.Eventually(t, gate.Ready, 5*time.Second, 20*time.Millisecond)
		inst := wrapper.Registered()
		require.NotNil(t, inst)
		require.True(t, admission.ValidInstance(inst, node.BootID(), multiSID))
		require.Equal(t, map[string]string{
			"svc":           label.Service,
			"profile":       label.Profile,
			"ver":           label.Version,
			"color":         label.Color,
			"node":          label.Node,
			"pantheon.boot": node.BootID(),
			"pantheon.sid":  sid.String(),
		}, inst.Metadata)

		raw, ok := etcd.Row(instKey)
		require.True(t, ok)
		var persisted registry.ServiceInstance
		require.NoError(t, json.Unmarshal(raw, &persisted))
		require.Equal(t, sid.String(), persisted.Metadata["pantheon.sid"])

		require.NoError(t, app.Stop())
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("player app stop timed out")
		}
		require.NoError(t, gate.Err())
	}

	t.Run("single_server_sid_1_valid_and_registered", func(t *testing.T) {
		runCase(t, false, startup.ServerID(1), nil, true)
	})
	t.Run("multi_sid_7_valid_and_registered", func(t *testing.T) {
		runCase(t, true, startup.ServerID(7), nil, true)
	})
	t.Run("missing_sid_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, true, startup.ServerID(7), func(s *registry.ServiceInstance) {
			delete(s.Metadata, metadataSIDKey)
		}, false)
	})
	t.Run("replaced_common_key_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, true, startup.ServerID(7), func(s *registry.ServiceInstance) {
			delete(s.Metadata, "profile")
			s.Metadata["extra"] = "DEV"
		}, false)
	})
	t.Run("extra_key_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, false, startup.ServerID(1), func(s *registry.ServiceInstance) {
			s.Metadata["extra"] = "unexpected"
		}, false)
	})
	t.Run("non_canonical_sid_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, true, startup.ServerID(7), func(s *registry.ServiceInstance) {
			s.Metadata[metadataSIDKey] = "07"
		}, false)
	})
}
