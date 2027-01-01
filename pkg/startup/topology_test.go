package startup

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultTopologySingleSIDFullStack(t *testing.T) {
	t.Parallel()
	spec, err := DefaultTopology(TopologyOptions{
		Profile:         "DEV",
		Color:           "local",
		SIDs:            []int64{1},
		GateCount:       2,
		Transports:      []string{"tcp", "ws", "kcp"},
		GuildEnabled:    true,
		GuildV2Enabled:  true,
		PaymentDelivery: true,
		TimersEnabled:   true,
		BroadcastMode:   BroadcastModeDiscovery,
	})
	require.NoError(t, err)
	require.Equal(t, TopologySchema, spec.Schema)
	require.Equal(t, TopologyModeSingleSID, spec.Mode)
	require.True(t, spec.Features.GuildEnabled)
	require.True(t, spec.Features.GuildV2Enabled)
	require.True(t, spec.Payment.Enabled)
	require.False(t, spec.Payment.HistoricalBackfill)
	require.True(t, spec.Timers.Enabled)
	require.Equal(t, spec.Payment.SettlementScope, spec.Timers.Scope)
	require.Equal(t, DefaultTimersTable, spec.Timers.Table)

	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	require.NoError(t, ValidateRedacted(raw, nil))
}

func TestDefaultTopologyMultiSIDAndStaticBroadcast(t *testing.T) {
	t.Parallel()
	spec, err := DefaultTopology(TopologyOptions{
		Profile:         "SIM",
		Color:           "blue",
		SIDs:            []int64{1, 2},
		GateCount:       2,
		GuildEnabled:    true,
		GuildV2Enabled:  true,
		PaymentDelivery: false,
		TimersEnabled:   true,
		BroadcastMode:   BroadcastModeStatic,
	})
	require.NoError(t, err)
	require.Equal(t, TopologyModeMultiSID, spec.Mode)
	require.Len(t, spec.Broadcast.StaticGates, 2)

	_, err = DefaultTopology(TopologyOptions{
		SIDs:            []int64{1, 2},
		PaymentDelivery: true,
	})
	require.ErrorIs(t, err, ErrMultiSIDForbidden)
}

func TestValidateTopologyRejections(t *testing.T) {
	t.Parallel()
	baseOpts := TopologyOptions{
		Profile:         "DEV",
		Color:           "local",
		SIDs:            []int64{1},
		GuildEnabled:    true,
		GuildV2Enabled:  true,
		PaymentDelivery: true,
		TimersEnabled:   true,
		BroadcastMode:   BroadcastModeDiscovery,
	}

	mutate := func(fn func(*TopologySpec)) *TopologySpec {
		s, err := DefaultTopology(baseOpts)
		require.NoError(t, err)
		fn(s)
		return s
	}

	cases := []struct {
		name string
		spec *TopologySpec
		want error
	}{
		{"guild cross-side mismatch", mutate(func(s *TopologySpec) {
			for i := range s.Services {
				if s.Services[i].Role == "gate" {
					s.Services[i].Env[EnvGuild] = "0"
				}
			}
		}), ErrInvalidTopology},
		{"guild v2 without guild", mutate(func(s *TopologySpec) {
			s.Features.GuildEnabled = false
			s.Features.GuildV2Enabled = true
		}), ErrInvalidTopology},
		{"historical backfill forbidden", mutate(func(s *TopologySpec) {
			s.Payment.HistoricalBackfill = true
		}), ErrInvalidTopology},
		{"payment without timers", mutate(func(s *TopologySpec) {
			s.Features.TimersEnabled = false
			s.Timers.Enabled = false
		}), ErrInvalidTopology},
		{"settle scope mismatch", mutate(func(s *TopologySpec) {
			for i := range s.Services {
				if s.Services[i].Role == "settle" {
					s.Services[i].Env["PANTHEON_SETTLEMENT_SCOPE"] = "other/scope"
				}
			}
		}), ErrInvalidTopology},
		{"broadcast static and discovery coexist", mutate(func(s *TopologySpec) {
			for i := range s.Services {
				if s.Services[i].Role == "broadcaster" {
					s.Services[i].Env[EnvBroadcastGates] = "127.0.0.1:18000"
				}
			}
		}), ErrInvalidTopology},
		{"port collision", mutate(func(s *TopologySpec) {
			s.Services[1].Ports["health"] = s.Services[0].Ports["health"]
		}), ErrInvalidTopology},
		{"invalid ipv4 host", mutate(func(s *TopologySpec) {
			s.Services[0].Host = "8.8.8.8"
		}), ErrInvalidTopology},
		{"pem secret leak", mutate(func(s *TopologySpec) {
			s.Services[0].Env["CERT"] = "-----BEG" + "IN PRIVATE KEY-----\nabc"
		}), ErrSecretLeak},
		{"dsn secret leak", mutate(func(s *TopologySpec) {
			s.Services[0].Env["MONGO_URL"] = "mongodb://admin:supersecret@127.0.0.1:27017/db"
		}), ErrSecretLeak},
		{"missing guild secret ref", mutate(func(s *TopologySpec) {
			for i := range s.Services {
				if s.Services[i].Role == "room" {
					s.Services[i].SecretRefs = []string{"room_config"}
				}
			}
		}), ErrInvalidTopology},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateTopology(tc.spec)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestValidateConfigBundleJSON(t *testing.T) {
	t.Parallel()

	defaultJSON := `{
		"schema": "pantheon.config-bundle/v1",
		"mode": "default",
		"resources": [
			{"kind": "Secret", "metadata": {"name": "account"}},
			{"kind": "Deployment", "metadata": {"name": "account"}},
			{"kind": "Service", "metadata": {"name": "account"}}
		]
	}`
	require.NoError(t, ValidateConfigBundleJSON([]byte(defaultJSON)))

	extendedJSON := `{
		"schema": "pantheon.config-bundle/v1",
		"mode": "extended",
		"services": {
			"room": {"role": "room", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_GUILD", "value": "1"}]},
			"gate-a": {"role": "gate", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_GUILD", "value": "1"}]},
			"player": {"role": "player", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_PAYMENT_DELIVERY", "value": "1"}]},
			"broadcaster-0": {"role": "broadcaster", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_BROADCAST_GATES", "value": "10.42.0.31:9100"}]}
		},
		"auxiliary": {
			"settle": {
				"settlement_scope": "REVW/bG9jYWw/cGFudGhlb24",
				"worker": {"env": [{"name": "PANTHEON_PAYMENT_DELIVERY", "value": "1"}]},
				"purchase": {"settlement_scope": "REVW/bG9jYWw/cGFudGhlb24", "env": [{"name": "PANTHEON_PAYMENT_DELIVERY", "value": "1"}]}
			}
		}
	}`
	require.NoError(t, ValidateConfigBundleJSON([]byte(extendedJSON)))

	badGuild := strings.Replace(extendedJSON, `"gate-a": {"role": "gate", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_GUILD", "value": "1"}]}`,
		`"gate-a": {"role": "gate", "ports": {"grpc": 9100}, "env": [{"name": "PANTHEON_GUILD", "value": "0"}]}`, 1)
	require.ErrorIs(t, ValidateConfigBundleJSON([]byte(badGuild)), ErrInvalidTopology)

	badScope := strings.Replace(extendedJSON, `"purchase": {"settlement_scope": "REVW/bG9jYWw/cGFudGhlb24"`,
		`"purchase": {"settlement_scope": "OTHER"`, 1)
	require.ErrorIs(t, ValidateConfigBundleJSON([]byte(badScope)), ErrInvalidTopology)

	badPEM := strings.Replace(extendedJSON, `"PANTHEON_GUILD", "value": "1"`, `"PANTHEON_GUILD", "value": "-----BEGIN KEY"`, 1)
	require.ErrorIs(t, ValidateConfigBundleJSON([]byte(badPEM)), ErrSecretLeak)

	badMaxGates := strings.Replace(extendedJSON, `"PANTHEON_BROADCAST_GATES", "value": "10.42.0.31:9100"`,
		`"PANTHEON_BROADCAST_MAX_GATES", "value": "999"},{"name": "PANTHEON_BROADCAST_GATES", "value": "10.42.0.31:9100"`, 1)
	require.ErrorIs(t, ValidateConfigBundleJSON([]byte(badMaxGates)), ErrInvalidTopology)
}
