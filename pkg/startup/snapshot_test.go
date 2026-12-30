package startup

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/sourcecontextpb"
)

func allGoroutineStacks() string {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, len(buf)*2)
	}
}

//nolint:paralleltest // mutates process env vars
func TestSnapshotConfigEquivalenceAndMultiTargetProtoScan(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
file_name: "${FILE_NAME:default.proto}"
label:
  service: "${SERVICE:roma.test.service}"
  profile: "${PROFILE:DEV}"
  color: "${COLOR:local}"
  zone: 7
  encrypted: true
  empty_explicit: "${EMPTY_KEY:fallback-not-used}"
  missing_default: "${MISSING_KEY:fallback-used}"
  missing_empty: "${MISSING_NO_DEFAULT}"
data:
  redis:
    addr: "${custom.redis_addr:127.0.0.1:6379}"
unknown_top_level:
  nested: "ignored-by-protojson"
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "extra.json"), []byte(`{
  "label": {
    "version": "v1.2.3-zone-${label.zone:0}-enc-${label.encrypted:false}"
  }
}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".hidden.yaml"), []byte("label: [corrupt\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0o700))

	t.Setenv("R72SNAP_PROFILE", "PROD")
	t.Setenv("R72SNAP_COLOR", "canary")
	t.Setenv("R72SNAP_EMPTY_KEY", "")
	t.Setenv("R72SNAP_FILE_NAME", "custom/service.proto")
	t.Setenv("R72SNAP_custom.redis_addr", "10.0.0.11:6379")

	var (
		pb  sourcecontextpb.SourceContext
		dst struct {
			Label struct {
				Service        string `json:"service"`
				Profile        string `json:"profile"`
				Color          string `json:"color"`
				Version        string `json:"version"`
				EmptyExplicit  string `json:"empty_explicit"`
				MissingDefault string `json:"missing_default"`
				MissingEmpty   string `json:"missing_empty"`
			} `json:"label"`
			Data struct {
				Redis struct {
					Addr string `json:"addr"`
				} `json:"redis"`
			} `json:"data"`
		}
		raw map[string]any
	)

	// Interleaved nil targets are skipped while both proto.Message and Go structs scan cleanly.
	err := LoadSnapshot(
		[]config.Source{env.NewSource("R72SNAP_"), file.NewSource(dir)},
		nil,
		&pb,
		nil,
		&dst,
		&raw,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, "custom/service.proto", pb.GetFileName())
	require.Equal(t, "roma.test.service", dst.Label.Service)
	require.Equal(t, "PROD", dst.Label.Profile)
	require.Equal(t, "canary", dst.Label.Color)
	require.Equal(t, "v1.2.3-zone-7-enc-true", dst.Label.Version)
	require.Empty(t, dst.Label.EmptyExplicit)
	require.Equal(t, "fallback-used", dst.Label.MissingDefault)
	require.Empty(t, dst.Label.MissingEmpty)
	require.Equal(t, "10.0.0.11:6379", dst.Data.Redis.Addr)
	require.NotNil(t, raw["unknown_top_level"])
}

func TestSnapshotConfigErrorsAndNonRecursiveSlices(t *testing.T) {
	t.Parallel()

	t.Run("scan before load and after close fail", func(t *testing.T) {
		t.Parallel()
		c := newSnapshotConfig()
		var out map[string]any
		require.Error(t, c.Scan(&out))

		require.NoError(t, c.Load())
		require.NoError(t, c.Close())
		require.Error(t, c.Scan(&out))
	})

	t.Run("nil source fails config_load", func(t *testing.T) {
		t.Parallel()
		var out map[string]any
		err := LoadSnapshot([]config.Source{nil}, &out)
		require.Error(t, err)
		stage, ok := StageOf(err)
		require.True(t, ok)
		require.Equal(t, StageConfigLoad, stage)
	})

	t.Run("unsupported extension and corrupt json fail config_load", func(t *testing.T) {
		t.Parallel()
		for name, fileContent := range map[string]struct {
			file    string
			content string
		}{
			"unsupported yml": {file: "config.yml", content: "label:\n  profile: DEV\n"},
			"corrupt json":    {file: "config.json", content: `{"label":`},
		} {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, fileContent.file), []byte(fileContent.content), 0o600))
			var out map[string]any
			err := LoadSnapshot([]config.Source{file.NewSource(dir)}, &out)
			require.Error(t, err, name)
			stage, ok := StageOf(err)
			require.True(t, ok, name)
			require.Equal(t, StageConfigLoad, stage, name)
		}
	})

	t.Run("nested list placeholders match Kratos non-recursive slice semantics", func(t *testing.T) {
		t.Parallel()
		src := &spySource{
			kvs: []*config.KeyValue{
				{Key: "VAL", Value: []byte("resolved")},
				{
					Key:    "nested.yaml",
					Format: "yaml",
					Value: []byte(`
flat:
  - "${VAL:fallback}"
  - inner: "${VAL:fallback}"
matrix:
  - - "${VAL:fallback}"
    - inner: "${VAL:fallback}"
`),
				},
			},
		}
		var got map[string]any
		require.NoError(t, LoadSnapshot([]config.Source{src}, &got))
		require.False(t, src.watchCalled.Load())

		require.Equal(t, []any{
			"resolved",
			map[string]any{"inner": "resolved"},
		}, got["flat"])
		require.Equal(t, []any{
			[]any{
				"${VAL:fallback}",
				map[string]any{"inner": "${VAL:fallback}"},
			},
		}, got["matrix"])
	})

	t.Run("convertSnapshotMap normalizes map[any]any and bytes", func(t *testing.T) {
		t.Parallel()
		got := convertSnapshotMap(map[any]any{
			1:      []byte("bytes-val"),
			"list": []any{map[any]any{true: []byte("nested")}},
		})
		require.Equal(t, map[string]any{
			"1":    "bytes-val",
			"list": []any{map[string]any{"true": "nested"}},
		}, got)
	})
}

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestLoadSnapshotNullPlaceholderRejectionAndContrasts(t *testing.T) {
	const envSentinel = "R72_ENV_SECRET_SENTINEL"

	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(log.LUTC)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	t.Setenv("R72NULL_REDIS_PASSWORD", envSentinel)

	rejectCases := []struct {
		name string
		yaml string
	}{
		{
			name: "referenced top-level null with default overrides env",
			yaml: "REDIS_PASSWORD: null\ndata:\n  password: \"${REDIS_PASSWORD:fallback}\"\n",
		},
		{
			name: "referenced top-level null without default",
			yaml: "REDIS_PASSWORD: null\ndata:\n  password: \"${REDIS_PASSWORD}\"\n",
		},
		{
			name: "referenced nested null in map",
			yaml: "nested:\n  secret: null\ndata:\n  password: \"${nested.secret:fallback}\"\n",
		},
		{
			name: "referenced null inside sequence",
			yaml: "ITEM: null\nitems:\n  - \"${ITEM:fallback}\"\n",
		},
	}

	for _, tc := range rejectCases {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(tc.yaml), 0o600))
		var dst map[string]any
		err := LoadSnapshot([]config.Source{env.NewSource("R72NULL_"), file.NewSource(dir)}, &dst)
		require.Error(t, err, tc.name)
		require.ErrorIs(t, err, errSnapshotNullPlaceholder, tc.name)
		stage, ok := StageOf(err)
		require.True(t, ok, tc.name)
		require.Equal(t, StageConfigLoad, stage, tc.name)
		require.NotContains(t, err.Error(), envSentinel, tc.name)
	}

	// Unreferenced null, explicit empty string, missing key with default, and valid value succeed.
	okDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(okDir, "config.yaml"), []byte(`
UNUSED_NULL: null
EMPTY_VAL: ""
VALID_VAL: "ok-value"
out:
  empty: "${EMPTY_VAL:fallback}"
  missing_default: "${ABSENT:fallback}"
  valid: "${VALID_VAL:fallback}"
  from_env: "${REDIS_PASSWORD:fallback}"
`), 0o600))

	var okDst struct {
		Out struct {
			Empty          string `json:"empty"`
			MissingDefault string `json:"missing_default"`
			Valid          string `json:"valid"`
			FromEnv        string `json:"from_env"`
		} `json:"out"`
	}
	require.NoError(t, LoadSnapshot([]config.Source{env.NewSource("R72NULL_"), file.NewSource(okDir)}, &okDst))
	require.Empty(t, okDst.Out.Empty)
	require.Equal(t, "fallback", okDst.Out.MissingDefault)
	require.Equal(t, "ok-value", okDst.Out.Valid)
	require.Equal(t, envSentinel, okDst.Out.FromEnv)

	// No Kratos logs or secrets leaked; original unlocked buffers and flags remain restored.
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
}

//nolint:paralleltest // verifies zero Kratos watcher goroutines and unlocked bytes.Buffer safety under -race.
func TestLoadSnapshotZeroWatchersOnSuccessAndSubsequentSourceFailure(t *testing.T) {
	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetFlags(log.LUTC | log.Lshortfile)
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	for range 20 {
		goodSrc := &spySource{
			kvs: []*config.KeyValue{{Key: "name", Value: []byte("roma")}},
		}
		var out map[string]any
		require.NoError(t, LoadSnapshot([]config.Source{goodSrc}, &out))
		require.Equal(t, "roma", out["name"])
		require.False(t, goodSrc.watchCalled.Load())

		// First source succeeds, second source fails: old Kratos config.New would already
		// have spawned a background watch goroutine for the first source.
		failSrc := &spySource{loadErr: errors.New("R72-SUBSEQUENT-SOURCE-SECRET")}
		err := LoadSnapshot([]config.Source{goodSrc, failSrc}, &out)
		require.Error(t, err)
		stage, ok := StageOf(err)
		require.True(t, ok)
		require.Equal(t, StageConfigLoad, stage)
		require.NotContains(t, err.Error(), "R72-SUBSEQUENT-SOURCE-SECRET")
		require.False(t, goodSrc.watchCalled.Load())
		require.False(t, failSrc.watchCalled.Load())

		// Reading unlocked bytes.Buffer immediately after Restore catches any late async writer under -race.
		require.Empty(t, slogBuf.String())
		require.Empty(t, stdBuf.String())
	}

	stacks := allGoroutineStacks()
	require.False(t, strings.Contains(stacks, "kratos/v3/config.(*config).watch"),
		"LoadSnapshot must never spawn Kratos background watcher goroutines")

	// Normal logging remains intact after repeated loads and failures.
	require.Equal(t, log.LUTC|log.Lshortfile, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("post-snapshot-slog-ok")
	log.Print("post-snapshot-std-ok")
	require.Contains(t, slogBuf.String(), "post-snapshot-slog-ok")
	require.Contains(t, stdBuf.String(), "post-snapshot-std-ok")
}
