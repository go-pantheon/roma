package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeConfigFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func validFields() map[string]string {
	return map[string]string{
		"account_url": `"http://127.0.0.1:8100"`,
		"gate_tcp":    `"127.0.0.1:7001"`,
		"client_key":  `"client.key"`,
		"server_cert": `"server.crt"`,
		"color":       `"blue"`,
		"server_id":   `1`,
		"room_id":     `901`,
		"room_type":   `4`,
	}
}

func buildJSON(fields map[string]string) string {
	parts := make([]string, 0, len(fields))
	for k, v := range fields {
		parts = append(parts, fmt.Sprintf("%q: %s", k, v))
	}
	return "{" + strings.Join(parts, ", ") + "}\n"
}

func TestLoadValid(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sub := filepath.Join(dir, "conf")
	require.NoError(t, os.MkdirAll(sub, 0o700))

	t.Run("relative paths resolved without opening PEM", func(t *testing.T) {
		t.Parallel()
		f := validFields()
		f["client_key"] = `"../certs/client.key"`
		f["server_cert"] = `"./server.crt"`
		path := writeConfigFile(t, sub, "service.json", buildJSON(f))

		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, Config{
			AccountURL: "http://127.0.0.1:8100",
			GateTCP:    "127.0.0.1:7001",
			ClientKey:  filepath.Join(dir, "certs", "client.key"),
			ServerCert: filepath.Join(sub, "server.crt"),
			Color:      "blue",
			ServerID:   1,
			RoomID:     901,
			RoomType:   4,
		}, cfg)
	})

	t.Run("absolute paths preserved and cleaned", func(t *testing.T) {
		t.Parallel()
		rawKey := filepath.Join(dir, "a", "..", "client.key")
		rawCert := filepath.Join(dir, "b", "..", "server.crt")
		f := validFields()
		f["client_key"] = fmt.Sprintf("%q", rawKey)
		f["server_cert"] = fmt.Sprintf("%q", rawCert)
		path := writeConfigFile(t, sub, "abs.json", buildJSON(f))

		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(dir, "client.key"), cfg.ClientKey)
		require.Equal(t, filepath.Join(dir, "server.crt"), cfg.ServerCert)
	})

	t.Run("account_url variants", func(t *testing.T) {
		t.Parallel()
		urls := []string{
			"http://127.0.0.1:8100",
			"http://127.0.0.1:8001",
			"http://127.0.0.2",
			"http://[::1]:8100",
			"https://account.dev.example",
			"https://account.dev.example:8443",
			"https://127.0.0.1:8443",
			"https://[::1]:8443",
		}
		for _, u := range urls {
			f := validFields()
			f["account_url"] = fmt.Sprintf("%q", u)
			path := writeConfigFile(t, dir, "url.json", buildJSON(f))
			cfg, err := Load(path)
			require.NoError(t, err, "account_url=%s", u)
			require.Equal(t, u, cfg.AccountURL)
		}
	})

	t.Run("gate_tcp variants", func(t *testing.T) {
		t.Parallel()
		gates := []string{
			"127.0.0.1:7001",
			"[::1]:7001",
			"gate.dev.example:7001",
			"localhost:7001",
		}
		for _, g := range gates {
			f := validFields()
			f["gate_tcp"] = fmt.Sprintf("%q", g)
			path := writeConfigFile(t, dir, "gate.json", buildJSON(f))
			cfg, err := Load(path)
			require.NoError(t, err, "gate_tcp=%s", g)
			require.Equal(t, g, cfg.GateTCP)
		}
	})

	t.Run("max positive int64", func(t *testing.T) {
		t.Parallel()
		const maxInt64 = "9223372036854775807"
		f := validFields()
		f["server_id"] = maxInt64
		f["room_id"] = maxInt64
		f["room_type"] = maxInt64
		path := writeConfigFile(t, dir, "max.json", buildJSON(f))

		cfg, err := Load(path)
		require.NoError(t, err)
		require.Equal(t, int64(9223372036854775807), cfg.ServerID)
		require.Equal(t, int64(9223372036854775807), cfg.RoomID)
		require.Equal(t, int64(9223372036854775807), cfg.RoomType)
	})

	t.Run("service.example.json", func(t *testing.T) {
		t.Parallel()
		examplePath := filepath.Join("..", "..", "service.example.json")
		roomdemoDir, err := filepath.Abs(filepath.Join("..", ".."))
		require.NoError(t, err)

		cfg, err := Load(examplePath)
		require.NoError(t, err)
		require.Equal(t, Config{
			AccountURL: "http://127.0.0.1:8100",
			GateTCP:    "127.0.0.1:7001",
			ClientKey:  filepath.Join(roomdemoDir, "client.key"),
			ServerCert: filepath.Join(roomdemoDir, "server.crt"),
			Color:      "local",
			ServerID:   1,
			RoomID:     901,
			RoomType:   4,
		}, cfg)
	})
}

func TestLoadFileErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	_, err := Load("")
	require.Error(t, err)

	_, err = Load("   ")
	require.Error(t, err)

	const missingSentinel = "SENTINEL_MISSING_PATH"
	_, err = Load(filepath.Join(dir, missingSentinel+".json"))
	require.Error(t, err)
	require.NotContains(t, err.Error(), missingSentinel)

	sub := filepath.Join(dir, "SENTINEL_DIR_PATH")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	_, err = Load(sub)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "SENTINEL_DIR_PATH")

	badUTF8 := writeConfigFile(t, dir, "utf8.json", string([]byte{'{', 0xff, '}'}))
	_, err = Load(badUTF8)
	require.Error(t, err)

	oversized := writeConfigFile(t, dir, "big.json", strings.Repeat(" ", (64<<10)+1))
	_, err = Load(oversized)
	require.Error(t, err)
}

func TestLoadStrictJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	t.Run("non-object roots", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{"null", "[]", "123", `"str"`} {
			path := writeConfigFile(t, dir, "root.json", body)
			_, err := Load(path)
			require.Error(t, err, "body=%s", body)
		}
	})

	t.Run("missing required fields", func(t *testing.T) {
		t.Parallel()
		for key := range validFields() {
			f := validFields()
			delete(f, key)
			path := writeConfigFile(t, dir, "missing.json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err, "missing=%s", key)
		}
	})

	t.Run("unknown key", func(t *testing.T) {
		t.Parallel()
		f := validFields()
		f["extra_secret_key"] = `"SENTINEL_UNKNOWN_VAL"`
		path := writeConfigFile(t, dir, "unknown.json", buildJSON(f))
		_, err := Load(path)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "extra_secret_key")
		require.NotContains(t, err.Error(), "SENTINEL_UNKNOWN_VAL")
	})

	t.Run("duplicate key", func(t *testing.T) {
		t.Parallel()
		raw := strings.TrimSuffix(strings.TrimSpace(buildJSON(validFields())), "}") + `, "color": "blue"}`
		path := writeConfigFile(t, dir, "dup.json", raw)
		_, err := Load(path)
		require.Error(t, err)
	})

	t.Run("non-canonical field names", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			oldKey, newKey string
		}{
			{"account_url", "Account_URL"},
			{"account_url", "accountUrl"},
			{"gate_tcp", "GATE_TCP"},
			{"room_id", "RoomId"},
		}
		for _, tc := range cases {
			f := validFields()
			v := f[tc.oldKey]
			delete(f, tc.oldKey)
			f[tc.newKey] = v
			path := writeConfigFile(t, dir, "case.json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err, "key=%s", tc.newKey)
			require.NotContains(t, err.Error(), tc.newKey)
		}
	})

	t.Run("trailing data", func(t *testing.T) {
		t.Parallel()
		base := strings.TrimSpace(buildJSON(validFields()))
		for _, tail := range []string{"{}", " null", " 1", " trailing"} {
			path := writeConfigFile(t, dir, "trail.json", base+tail)
			_, err := Load(path)
			require.Error(t, err, "tail=%q", tail)
		}
	})
}

func TestLoadFieldValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	t.Run("account_url", func(t *testing.T) {
		t.Parallel()
		badURLs := []string{
			"http://192.168.1.1:8100",
			"http://0.0.0.0:8100",
			"http://example.com:8100",
			"http://localhost:8100",
			"http://[::ffff:127.0.0.1]:8100",
			"ftp://127.0.0.1:8100",
			"ws://127.0.0.1:8100",
			"HTTP://127.0.0.1:8100",
			"https://user:secret@example.com",
			"http://user@127.0.0.1:8100",
			"http://127.0.0.1:8100/",
			"https://example.com/accounts/v1",
			"http://127.0.0.1:8100?a=1",
			"http://127.0.0.1:8100?",
			"http://127.0.0.1:8100#x",
			"http://127.0.0.1:8100#",
			"http://127.0.0.1:0",
			"http://127.0.0.1:65536",
			"http://127.0.0.1:08100",
			"http://127.0.0.1:",
			"https://0.0.0.0:8443",
			"https://[::]:8443",
			"https://999.999.999.999:8443",
			"https://",
		}
		for _, u := range badURLs {
			f := validFields()
			f["account_url"] = fmt.Sprintf("%q", u)
			path := writeConfigFile(t, dir, "bad_url.json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err, "account_url=%q", u)
		}
	})

	t.Run("gate_tcp", func(t *testing.T) {
		t.Parallel()
		badGates := []string{
			"127.0.0.1",
			":7001",
			"0.0.0.0:7001",
			"[::]:7001",
			"127.0.0.1:0",
			"127.0.0.1:65536",
			"127.0.0.1:07001",
			"127.0.0.1:http",
			"tcp://127.0.0.1:7001",
			"127.0.0.1:7001/ws",
			" 127.0.0.1:7001",
			"999.999.999.999:7001",
			"127.1:7001",
		}
		for _, g := range badGates {
			f := validFields()
			f["gate_tcp"] = fmt.Sprintf("%q", g)
			path := writeConfigFile(t, dir, "bad_gate.json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err, "gate_tcp=%q", g)
		}
	})

	t.Run("client_key and server_cert", func(t *testing.T) {
		t.Parallel()
		badVals := []string{`""`, `"   "`, `"."`, `".."`, `"certs/"`, `"a\nb"`, `"a\u0000b"`, `123`, `null`, `{}`}
		for _, key := range []string{"client_key", "server_cert"} {
			for _, v := range badVals {
				f := validFields()
				f[key] = v
				path := writeConfigFile(t, dir, "bad_path.json", buildJSON(f))
				_, err := Load(path)
				require.Error(t, err, "%s=%s", key, v)
			}
		}
	})

	t.Run("color", func(t *testing.T) {
		t.Parallel()
		badColors := []string{`"bl\u0080ue"`, `"bl\u009fue"`, `""`, `" blue"`, `"blue "`, `"blue 1"`, `"blue\n"`, `"blue\t"`, `123`, `null`, `{}`}
		for _, v := range badColors {
			f := validFields()
			f["color"] = v
			path := writeConfigFile(t, dir, "bad_color.json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err, "color=%s", v)
		}
	})

	t.Run("positive int64 fields", func(t *testing.T) {
		t.Parallel()
		badNums := []string{`0`, `-1`, `1.0`, `1.5`, `1e2`, `"1"`, `9223372036854775808`, `null`, `true`, `{}`}
		for _, key := range []string{"server_id", "room_id", "room_type"} {
			for _, v := range badNums {
				f := validFields()
				f[key] = v
				path := writeConfigFile(t, dir, "bad_num.json", buildJSON(f))
				_, err := Load(path)
				require.Error(t, err, "%s=%s", key, v)
			}
		}
	})
}

func TestLoadErrorRedactsValues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	cases := []struct {
		name     string
		key      string
		value    string
		sentinel string
	}{
		{"unknown key", "SENTINEL_UNKNOWN_KEY", `"SENTINEL_SECRET_VALUE"`, "SENTINEL_UNKNOWN_KEY"},
		{"unknown value", "SENTINEL_UNKNOWN_KEY", `"SENTINEL_SECRET_VALUE"`, "SENTINEL_SECRET_VALUE"},
		{"account_url userinfo", "account_url", `"https://user:SENTINEL_SECRET_VALUE@example.com"`, "SENTINEL_SECRET_VALUE"},
		{"account_url query", "account_url", `"http://127.0.0.1:8100?token=SENTINEL_SECRET_VALUE"`, "SENTINEL_SECRET_VALUE"},
		{"gate_tcp", "gate_tcp", `"SENTINEL_SECRET_VALUE"`, "SENTINEL_SECRET_VALUE"},
		{"client_key", "client_key", `"SENTINEL_SECRET_VALUE/"`, "SENTINEL_SECRET_VALUE"},
		{"color", "color", `"bad SENTINEL_SECRET_VALUE"`, "SENTINEL_SECRET_VALUE"},
		{"number string", "room_id", `"SENTINEL_SECRET_VALUE"`, "SENTINEL_SECRET_VALUE"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := validFields()
			f[tc.key] = tc.value
			path := writeConfigFile(t, dir, tc.name+".json", buildJSON(f))
			_, err := Load(path)
			require.Error(t, err)
			require.NotContains(t, err.Error(), tc.sentinel)
		})
	}
}
