package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	"github.com/stretchr/testify/require"
)

func unsetPrefixedEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		for _, key := range []string{profile.OrgPrefix + name, profile.OrgPrefix + "_" + name} {
			if _, exists := os.LookupEnv(key); exists {
				t.Setenv(key, "")
				require.NoError(t, os.Unsetenv(key))
			}
		}
	}
}

func TestRoomConfigExcludesGuildEnvKeysFromCache(t *testing.T) {
	const (
		syntheticSource = "pantheon_guild:synthetic-secret@127.0.0.1:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false"
		syntheticUUID   = "0123456789abcdef0123456789abcdef"
	)

	yamlContent := `label:
  service: "${SERVICE:roma.room.service}"
  profile: "${PROFILE:DEV}"
  version: "${VERSION:v0.0.1}"
  color: "${COLOR:local}"
  node: "${NODE:room-default}"
  language: "${LANGUAGE:en}"
data:
  mongo:
    source: "${MONGO_SOURCE:default-primary-mongo}"
    database: "pantheon"
  redis:
    addr: "127.0.0.1:6379"
guild_probe:
  source_default: "${GUILD_MONGO_SOURCE:fallback-source}"
  source_raw: "${GUILD_MONGO_SOURCE}"
  uuid_default: "${GUILD_UUID:fallback-uuid}"
  uuid_raw: "${GUILD_UUID}"
  other_key: "${GUILD_OTHER_KEY:fallback-other}"
`
	confDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(yamlContent), 0o600))

	cases := []struct {
		name  string
		set   bool
		value string
	}{
		{name: "guild_unset", set: false},
		{name: "guild_zero", set: true, value: "0"},
		{name: "guild_one", set: true, value: "1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unsetPrefixedEnv(t,
				"SERVICE", "PROFILE", "VERSION", "COLOR", "NODE", "LANGUAGE", "MONGO_SOURCE",
				"GUILD", "GUILD_MONGO_SOURCE", "GUILD_UUID", "GUILD_OTHER_KEY",
				"LABEL", "DATA", "GUILD_PROBE",
				guild.EnvMongoSource, guild.EnvCollectionUUID,
			)
			if tc.set {
				t.Setenv(guild.EnvEnabled, tc.value)
			}
			t.Setenv(guild.EnvMongoSource, syntheticSource)
			t.Setenv(guild.EnvCollectionUUID, syntheticUUID)
			t.Setenv("PANTHEON_COLOR", "blue")
			t.Setenv("PANTHEON_NODE", "room-a")
			t.Setenv("PANTHEON_MONGO_SOURCE", "primary-from-env")
			t.Setenv("PANTHEON_GUILD_OTHER_KEY", "kept-other-val")

			c := newRoomConfig(confDir)
			defer func() { require.NoError(t, c.Close()) }()
			require.NoError(t, c.Load())

			var bc conf.Bootstrap
			require.NoError(t, c.Scan(&bc))
			require.Equal(t, "roma.room.service", bc.GetLabel().GetService())
			require.Equal(t, "DEV", bc.GetLabel().GetProfile())
			require.Equal(t, "blue", bc.GetLabel().GetColor())
			require.Equal(t, "room-a", bc.GetLabel().GetNode())
			require.Equal(t, "primary-from-env", bc.GetData().GetMongo().GetSource())
			require.Equal(t, "pantheon", bc.GetData().GetMongo().GetDatabase())

			// Filtered keys must never enter Kratos general config cache.
			for _, key := range []string{
				"GUILD_MONGO_SOURCE",
				"GUILD_UUID",
				guild.EnvMongoSource,
				guild.EnvCollectionUUID,
			} {
				_, err := c.Value(key).String()
				require.ErrorIs(t, err, config.ErrNotFound, "key=%s", key)
			}

			// Placeholders in YAML must not resolve to the excluded guild env values.
			var probe struct {
				GuildProbe struct {
					SourceDefault string `json:"source_default"`
					SourceRaw     string `json:"source_raw"`
					UUIDDefault   string `json:"uuid_default"`
					UUIDRaw       string `json:"uuid_raw"`
					OtherKey      string `json:"other_key"`
				} `json:"guild_probe"`
			}
			require.NoError(t, c.Scan(&probe))
			require.Equal(t, "fallback-source", probe.GuildProbe.SourceDefault)
			require.Empty(t, probe.GuildProbe.SourceRaw)
			require.Equal(t, "fallback-uuid", probe.GuildProbe.UUIDDefault)
			require.Empty(t, probe.GuildProbe.UUIDRaw)
			require.Equal(t, "kept-other-val", probe.GuildProbe.OtherKey)

			// Non-excluded PANTHEON_* keys remain cached in Kratos config.
			colorVal, err := c.Value("COLOR").String()
			require.NoError(t, err)
			require.Equal(t, "blue", colorVal)
			otherVal, err := c.Value("GUILD_OTHER_KEY").String()
			require.NoError(t, err)
			require.Equal(t, "kept-other-val", otherVal)
			if tc.set {
				guildFlag, err := c.Value("GUILD").String()
				require.NoError(t, err)
				require.Equal(t, tc.value, guildFlag)
			} else {
				_, err := c.Value("GUILD").String()
				require.ErrorIs(t, err, config.ErrNotFound)
			}

			// Process environment must remain untouched for guild.NewProduction.
			gotSource, ok := os.LookupEnv(guild.EnvMongoSource)
			require.True(t, ok)
			require.Equal(t, syntheticSource, gotSource)
			gotUUID, ok := os.LookupEnv(guild.EnvCollectionUUID)
			require.True(t, ok)
			require.Equal(t, syntheticUUID, gotUUID)
		})
	}
}

func TestRoomConfigFileOverridesEnvPriorityAndKeepsDoubleUnderscoreKeys(t *testing.T) {
	const (
		syntheticSource = "pantheon_guild:real-secret@127.0.0.1:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false"
		syntheticUUID   = "fedcba9876543210fedcba9876543210"
	)

	// File key "COLOR" overrides env key "COLOR" because file.NewSource is listed
	// after env source in config.WithSource (matching original Kratos source order).
	yamlContent := `COLOR: file-color
label:
  color: "${COLOR:local}"
`
	confDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(yamlContent), 0o600))

	unsetPrefixedEnv(t, "COLOR", "GUILD_MONGO_SOURCE", "GUILD_UUID", "GUILD_MONGO_SOURCE_EXTRA", "LABEL")
	t.Setenv("PANTHEON_COLOR", "env-color")
	t.Setenv(guild.EnvMongoSource, syntheticSource)
	t.Setenv(guild.EnvCollectionUUID, syntheticUUID)
	// Filtering runs before prefix stripping: double-underscore keys are distinct
	// raw env vars, not real guild config keys, so they must not be removed.
	t.Setenv("PANTHEON__GUILD_MONGO_SOURCE", "not-real-guild-source")
	t.Setenv("PANTHEON__GUILD_UUID", "not-real-guild-uuid")
	t.Setenv("PANTHEON_GUILD_MONGO_SOURCE_EXTRA", "extra-kept")

	c := newRoomConfig(confDir)
	defer func() { require.NoError(t, c.Close()) }()
	require.NoError(t, c.Load())

	// Original priority: file source overrides top-level key, while placeholder
	// expansion uses the merged value.
	topColor, err := c.Value("COLOR").String()
	require.NoError(t, err)
	require.Equal(t, "file-color", topColor)

	var bc conf.Bootstrap
	require.NoError(t, c.Scan(&bc))
	require.Equal(t, "file-color", bc.GetLabel().GetColor())

	// Real guild secrets never entered Kratos cache; only the distinct non-target raw keys did.
	gotSource, err := c.Value("GUILD_MONGO_SOURCE").String()
	require.NoError(t, err)
	require.Equal(t, "not-real-guild-source", gotSource)
	require.NotEqual(t, syntheticSource, gotSource)

	gotUUID, err := c.Value("GUILD_UUID").String()
	require.NoError(t, err)
	require.Equal(t, "not-real-guild-uuid", gotUUID)
	require.NotEqual(t, syntheticUUID, gotUUID)

	gotExtra, err := c.Value("GUILD_MONGO_SOURCE_EXTRA").String()
	require.NoError(t, err)
	require.Equal(t, "extra-kept", gotExtra)
}

func TestRoomEnvSourceLoadAndWatchSemantics(t *testing.T) {
	t.Parallel()

	src := &roomEnvSource{
		prefix: profile.OrgPrefix,
		environ: func() []string {
			return []string{
				"=empty-key",
				"UNRELATED=1",
				"PANTHEON_=prefix-only",
				"PANTHEON_NODE=room-1",
				"PANTHEON_GUILD=1",
				guild.EnvMongoSource + "=secret-uri",
				guild.EnvCollectionUUID + "=secret-uuid",
				"PANTHEON__CUSTOM=double-prefix",
			}
		},
	}

	kvs, err := src.Load()
	require.NoError(t, err)
	got := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		got[kv.Key] = string(kv.Value)
	}
	require.Equal(t, map[string]string{
		"NODE":   "room-1",
		"GUILD":  "1",
		"CUSTOM": "double-prefix",
	}, got)

	watcher, err := src.Watch()
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, nextErr := watcher.Next()
		done <- nextErr
	}()
	select {
	case err := <-done:
		t.Fatalf("watcher returned before Stop: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	require.NoError(t, watcher.Stop())
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not stop")
	}
}
