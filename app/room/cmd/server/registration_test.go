package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/internal/registrationtest"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"
)

//nolint:paralleltest // mutates PANTHEON_MULTI_SID and global profile.SetGRPCEndpoint.
func TestRoomNewAppActualMetadataWithRealRegistrar(t *testing.T) {
	runCase := func(t *testing.T, multiSID bool, sid startup.ServerID, mutate func(*registry.ServiceInstance), wantOK bool) {
		t.Helper()
		if multiSID {
			t.Setenv(startup.EnvMultiSID, "1")
		} else {
			t.Setenv(startup.EnvMultiSID, "")
			require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
		}

		etcd, dialOpt := registrationtest.StartEtcd(t, 89)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379"}, ClusterID: 89, HasClusterID: true}
		client, cleanupClient, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialOpt)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanupClient()) })

		label := &conf.Label{
			Service: "roma.room.service",
			Profile: "DEV",
			Color:   "blue",
			Version: "v0.0.1",
			Node:    "room-0",
		}
		node, stopNode, err := ownership.StartForSlot(client, label.Profile, label.Service, label.Color, label.Node)
		require.NoError(t, err)
		defer stopNode()

		gate := admission.New(node)
		realReg, stopReg, err := admission.NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, registrationtest.ControlDir(t, "r74-r-*"))
		require.NoError(t, err)
		defer stopReg()

		wrapper := registrationtest.NewInterceptRegistrar(realReg, mutate)
		rooms, stopRooms := biz.NewRoomUseCase(&shutdownRooms{}, node)
		defer stopRooms()

		healthSrv := &health.Server{
			Server: http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "127.0.0.1:8000"})),
		}
		httpSrv := http.NewServer(http.Listener(bufconn.Listen(1024)), http.Endpoint(&url.URL{Scheme: "http", Host: "127.0.0.1:8100"}))
		grpcSrv := grpc.NewServer(grpc.Listener(bufconn.Listen(1024)), grpc.Endpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"}))

		shard := placement.Shard{Index: 0, Count: 2}
		app, err := newApp(httpSrv, grpcSrv, healthSrv, label, wrapper, shard, node, rooms, nil, gate, sid)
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
			"svc":             label.Service,
			"profile":         label.Profile,
			"ver":             label.Version,
			"color":           label.Color,
			"node":            label.Node,
			"pantheon.boot":   node.BootID(),
			"pantheon.sid":    sid.String(),
			"pantheon.shard":  "0",
			"pantheon.shards": "2",
		}, inst.Metadata)

		raw, ok := etcd.Row(instKey)
		require.True(t, ok)
		var persisted registry.ServiceInstance
		require.NoError(t, json.Unmarshal(raw, &persisted))
		require.Equal(t, sid.String(), persisted.Metadata["pantheon.sid"])
		require.Equal(t, "0", persisted.Metadata["pantheon.shard"])
		require.Equal(t, "2", persisted.Metadata["pantheon.shards"])

		require.NoError(t, app.Stop())
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("room app stop timed out")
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
	t.Run("missing_shard_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, false, startup.ServerID(1), func(s *registry.ServiceInstance) {
			delete(s.Metadata, "pantheon.shard")
		}, false)
	})
	t.Run("replaced_common_key_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, true, startup.ServerID(7), func(s *registry.ServiceInstance) {
			delete(s.Metadata, "color")
			s.Metadata["extra"] = "blue"
		}, false)
	})
	t.Run("extra_key_rejected_by_real_registrar", func(t *testing.T) {
		runCase(t, false, startup.ServerID(1), func(s *registry.ServiceInstance) {
			s.Metadata["extra"] = "unexpected"
		}, false)
	})
}
