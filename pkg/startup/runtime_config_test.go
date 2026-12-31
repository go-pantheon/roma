package startup

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func mapLookup(values map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := values[k]
		return v, ok
	}
}

func TestResolveRuntimeConfig(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		cfg, err := ResolveRuntimeConfig(mapLookup(nil))
		require.NoError(t, err)
		require.Equal(t, ServerID(1), cfg.Storage.SID)
		require.False(t, cfg.Storage.MultiSID)
		require.Equal(t, PrimaryDatabase, cfg.Storage.Database)
		require.False(t, cfg.PaymentDelivery)
		require.False(t, cfg.GuildEnabled)
	})

	t.Run("single_server_features_enabled", func(t *testing.T) {
		t.Parallel()
		cfg, err := ResolveRuntimeConfig(mapLookup(map[string]string{
			EnvServerID:        "3",
			EnvPaymentDelivery: "1",
			EnvGuild:           "1",
		}))
		require.NoError(t, err)
		require.Equal(t, ServerID(3), cfg.Storage.SID)
		require.Equal(t, PrimaryDatabase, cfg.Storage.Database)
		require.True(t, cfg.PaymentDelivery)
		require.True(t, cfg.GuildEnabled)
	})

	t.Run("multi_sid_secondary_allows_guild_forbids_delivery", func(t *testing.T) {
		t.Parallel()
		cfg, err := ResolveRuntimeConfig(mapLookup(map[string]string{
			EnvMultiSID:        "1",
			EnvServerID:        "2",
			EnvPaymentDelivery: "0",
			EnvGuild:           "1",
		}))
		require.NoError(t, err)
		require.True(t, cfg.Storage.MultiSID)
		require.True(t, cfg.Storage.IsSecondary())
		require.Equal(t, "pantheon_s2", cfg.Storage.Database)
		require.False(t, cfg.PaymentDelivery)
		require.True(t, cfg.GuildEnabled)

		_, err = ResolveRuntimeConfig(mapLookup(map[string]string{
			EnvMultiSID:        "1",
			EnvServerID:        "1",
			EnvPaymentDelivery: "1",
		}))
		require.ErrorIs(t, err, ErrMultiSIDForbidden)
	})

	t.Run("invalid_flags_fail_closed", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			env  map[string]string
			want error
		}{
			{"bad_sid", map[string]string{EnvServerID: "0"}, ErrInvalidServerID},
			{"bad_multi_sid", map[string]string{EnvMultiSID: "0"}, ErrInvalidMultiSID},
			{"bad_delivery", map[string]string{EnvPaymentDelivery: "true"}, ErrInvalidPaymentDelivery},
			{"empty_delivery", map[string]string{EnvPaymentDelivery: ""}, ErrInvalidPaymentDelivery},
			{"bad_guild", map[string]string{EnvGuild: "yes"}, ErrInvalidGuild},
			{"empty_guild", map[string]string{EnvGuild: ""}, ErrInvalidGuild},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := ResolveRuntimeConfig(mapLookup(tc.env))
				require.ErrorIs(t, err, tc.want)
			})
		}
	})
}
