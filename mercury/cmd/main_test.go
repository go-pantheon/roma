package main

import (
	"bytes"
	"context"
	"crypto/x509/pkix"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

func TestCommandReturnsWithoutSignal(t *testing.T) {
	t.Parallel()
	for _, want := range []error{nil, errors.New("heartbeat rejected"), context.Canceled} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		if errors.Is(want, context.Canceled) {
			cancel()
		}
		done := make(chan error, 1)
		go func() {
			done <- run(ctx, func(c context.Context) error {
				if c.Err() != nil {
					return c.Err()
				}
				return want
			})
		}()
		select {
		case got := <-done:
			cancel()
			require.ErrorIs(t, got, want)
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("command still waiting for signal")
		}
	}
}

func writeMercuryConfigFile(t *testing.T, dir, content string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600))
	return dir
}

func validMercuryYAML(aesKey, cliPriPEM, svrCertPEM string, firstUID, workerCount, serverID int64, heartbeat, workMin string) string {
	indentPEM := func(pemBytes string) string {
		lines := strings.Split(strings.TrimRight(pemBytes, "\n"), "\n")
		for i := range lines {
			lines[i] = "  " + lines[i]
		}
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf(`label:
  profile: "DEV"
  color: "local"
  unencrypted: false
gate:
  addr:
    - "127.0.0.1:17001"
log:
  type: "json"
  level: "error"
app:
  first_uid: %d
  server_id: %d
  worker_count: %d
  login_interval: 1s
  heartbeat_interval: %s
  work_min_interval: %s
account_aes_key: %q
client_cert_private_key: |
%s
server_cert: |
%s
`, firstUID, serverID, workerCount, heartbeat, workMin, aesKey, indentPEM(cliPriPEM), indentPEM(svrCertPEM))
}

func TestMercuryCLISubprocessNegativeCases(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "mercury-startup-helper" {
		os.Args = append([]string{"mercury"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}
	t.Parallel()

	binary, err := os.Executable()
	require.NoError(t, err)

	validCatalog, err := filepath.Abs("../../gen/gamedata/json")
	require.NoError(t, err)

	missingConfDir := filepath.Join(t.TempDir(), "R64-MISSING-CONF-SECRET")

	badYAMLDir := writeMercuryConfigFile(t, t.TempDir(),
		"password: \"R64-YAML-SECRET\"\nsource: \"postgresql://u:R64-DSN-PASS@127.0.0.1:1/db\"\nbroken: [unterminated\n",
	)
	badScanDir := writeMercuryConfigFile(t, t.TempDir(),
		"label: \"R64-SCAN-LABEL-SECRET\"\n",
	)
	emptyDir := writeMercuryConfigFile(t, t.TempDir(), "{}\n")
	partialDir := writeMercuryConfigFile(t, t.TempDir(), "label:\n  profile: \"R64-PARTIAL-SECRET\"\n")
	emptyGateDir := writeMercuryConfigFile(t, t.TempDir(),
		"label:\n  profile: \"DEV\"\n  color: \"local\"\nlog:\n  type: \"json\"\n  level: \"error\"\ngate:\n  addr:\n    - \"  \"\napp:\n  first_uid: 1\n  worker_count: 1\n  heartbeat_interval: 5s\n  work_min_interval: 1s\naccount_aes_key: \"R64-AES-SECRET\"\nclient_cert_private_key: \"R64-KEY-SECRET\"\nserver_cert: \"R64-CERT-SECRET\"\n",
	)
	uidOverflowDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML("R64-OVERFLOW-AES", "R64-OVERFLOW-KEY", "R64-OVERFLOW-CERT", math.MaxInt64, 2, 0, "5s", "1s"),
	)
	badHeartbeatDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML("R64-HB-AES", "R64-HB-KEY", "R64-HB-CERT", 1, 1, 0, "0s", "1s"),
	)
	badWorkIntervalDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML("r64-work-aes", "r64-work-key", "r64-work-cert", 1, 1, 0, "5s", "-1s"),
	)
	badServerIDDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML("r64-srv-aes", "r64-srv-key", "r64-srv-cert", 1, 1, -1, "5s", "1s"),
	)
	const (
		badAESMarker  = "r64-bad-aes-marker"
		badKeyMarker  = "r64-bad-key-marker"
		badCertMarker = "r64-bad-cert-marker"
	)
	badSecretDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML(badAESMarker, badKeyMarker, badCertMarker, 1, 1, 0, "5s", "1s"),
	)

	missingCatalogDir := filepath.Join(t.TempDir(), "R64-MISSING-CATALOG-SECRET")
	badPrizeCatalogDir := filepath.Join(t.TempDir(), "R64-BADPRIZE-CATALOG-SECRET")
	require.NoError(t, os.CopyFS(badPrizeCatalogDir, os.DirFS(validCatalog)))
	require.NoError(t, os.WriteFile(
		filepath.Join(badPrizeCatalogDir, "RechargeProduct.json"),
		[]byte(`[{"ID":1,"Name":"Gift","ProductID":1,"Price":99,"Prize":{}}]`),
		0o600,
	))

	cases := []struct {
		name      string
		args      []string
		wantCode  int
		wantStage string
		forbidden []string
	}{
		{
			name:      "invalid_flag",
			args:      []string{"-bad=R64-ARG-SECRET"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"R64-ARG-SECRET", "bad", "panic"},
		},
		{
			name:      "missing_conf_value",
			args:      []string{"-conf"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"conf", "panic"},
		},
		{
			name:      "missing_gamedata_value",
			args:      []string{"-gamedata"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"gamedata", "panic"},
		},
		{
			name:      "positional_arg",
			args:      []string{"-conf", badSecretDir, "R64-POS-SECRET"},
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"R64-POS-SECRET", badSecretDir, "panic"},
		},
		{
			name:      "empty_conf_path",
			args:      []string{"-conf", "   ", "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigPath,
			forbidden: []string{validCatalog, "panic"},
		},
		{
			name:      "empty_gamedata_path",
			args:      []string{"-conf", badSecretDir, "-gamedata", "   "},
			wantCode:  1,
			wantStage: startup.StageConfigPath,
			forbidden: []string{badSecretDir, "panic"},
		},
		{
			name:      "missing_conf_dir",
			args:      []string{"-conf", missingConfDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigLoad,
			forbidden: []string{"R64-MISSING-CONF-SECRET", missingConfDir, "no such file", "panic"},
		},
		{
			name:      "broken_yaml",
			args:      []string{"-conf", badYAMLDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigLoad,
			forbidden: []string{"R64-YAML-SECRET", "R64-DSN-PASS", "postgresql://", badYAMLDir, "panic"},
		},
		{
			name:      "type_mismatch_label",
			args:      []string{"-conf", badScanDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigScan,
			forbidden: []string{"R64-SCAN-LABEL-SECRET", badScanDir, "panic"},
		},
		{
			name:      "required_empty",
			args:      []string{"-conf", emptyDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{emptyDir, "panic"},
		},
		{
			name:      "required_partial",
			args:      []string{"-conf", partialDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"R64-PARTIAL-SECRET", partialDir, "panic"},
		},
		{
			name:      "required_blank_gate_addr",
			args:      []string{"-conf", emptyGateDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"R64-AES-SECRET", "R64-KEY-SECRET", "R64-CERT-SECRET", emptyGateDir, "panic"},
		},
		{
			name:      "required_uid_overflow",
			args:      []string{"-conf", uidOverflowDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"R64-OVERFLOW-AES", uidOverflowDir, "panic"},
		},
		{
			name:      "required_non_positive_heartbeat",
			args:      []string{"-conf", badHeartbeatDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"R64-HB-AES", badHeartbeatDir, "panic"},
		},
		{
			name:      "required_non_positive_work_interval",
			args:      []string{"-conf", badWorkIntervalDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"r64-work-aes", badWorkIntervalDir, "panic"},
		},
		{
			name:      "required_negative_server_id",
			args:      []string{"-conf", badServerIDDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{"r64-srv-aes", badServerIDDir, "panic"},
		},
		{
			name:      "missing_catalog_before_bad_secret",
			args:      []string{"-conf", badSecretDir, "-gamedata", missingCatalogDir},
			wantCode:  1,
			wantStage: startup.StageCatalogLoad,
			forbidden: []string{"R64-MISSING-CATALOG-SECRET", badAESMarker, badKeyMarker, badCertMarker, missingCatalogDir, badSecretDir, "panic:", "goroutine "},
		},
		{
			name:      "bad_prize_catalog_before_bad_secret",
			args:      []string{"-conf", badSecretDir, "-gamedata", badPrizeCatalogDir},
			wantCode:  1,
			wantStage: startup.StageCatalogLoad,
			forbidden: []string{"R64-BADPRIZE-CATALOG-SECRET", badAESMarker, badPrizeCatalogDir, badSecretDir, "RechargeProduct", "panic:", "goroutine "},
		},
		{
			name:      "valid_catalog_bad_secret",
			args:      []string{"-conf", badSecretDir, "-gamedata", validCatalog},
			wantCode:  1,
			wantStage: startup.StageDependencyInit,
			forbidden: []string{badAESMarker, badKeyMarker, badCertMarker, badSecretDir, validCatalog, "panic:", "goroutine "},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmdArgs := append([]string{"-test.run=^TestMercuryCLISubprocessNegativeCases$", "--", "mercury-startup-helper"}, tc.args...)
			cmd := exec.CommandContext(t.Context(), binary, cmdArgs...) // #nosec G204 -- Re-exec this test binary with isolated fixtures.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, tc.wantCode, exitErr.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "mercury startup failed stage="+tc.wantStage+"\n", stderr.String())
			for _, bad := range tc.forbidden {
				require.NotContains(t, stderr.String(), bad)
			}
		})
	}

	for _, helpFlag := range []string{"-h", "--help"} {
		t.Run("help_"+helpFlag, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestMercuryCLISubprocessNegativeCases$", "--", "mercury-startup-helper", helpFlag) // #nosec G204 -- Re-exec this test binary with fixed help flag.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), "Usage of mercury:")
			require.Contains(t, stderr.String(), "-conf")
			require.Contains(t, stderr.String(), "-gamedata")
		})
	}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

//nolint:paralleltest // mutates process env, gamedata, core, security, and default log globals.
func TestMercuryRunCLIPositiveSyntheticSecretsEnvPriorityAndLogRestore(t *testing.T) {
	validCatalog, err := filepath.Abs("../../gen/gamedata/json")
	require.NoError(t, err)

	cliPair, err := certificate.GenKeyPair()
	require.NoError(t, err)
	cliPriPEM, err := certificate.ExportPriToPEM(cliPair.Pri)
	require.NoError(t, err)

	svrCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "mercury-r64-test"}, 1)
	require.NoError(t, err)

	// Verify server_id=0 compatibility, max int64 UID boundary (MaxInt64 + 1 - 1 = MaxInt64),
	// and env->file override priority using synthetic ephemeral credentials.
	aesKey := strings.Repeat("k", 32)
	confDir := writeMercuryConfigFile(t, t.TempDir(),
		validMercuryYAML(aesKey, string(cliPriPEM), string(svrCert.CertPEM), math.MaxInt64, 1, 0, "5s", "1s"),
	)

	slogBuf := &safeBuffer{}
	stdBuf := &safeBuffer{}
	prevSlog := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(slogBuf, nil)))
	log.SetFlags(log.LUTC)
	log.SetOutput(stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	})

	// Failed startup must restore logs cleanly before returning.
	var stderr bytes.Buffer
	failErr := runCLI([]string{"-conf", confDir, "-gamedata", filepath.Join(t.TempDir(), "missing")}, &stderr, func(*slog.Logger) func(context.Context) error {
		t.Fatal("runner must not be invoked on catalog_load failure")
		return nil
	})
	stage, ok := startup.StageOf(failErr)
	require.True(t, ok)
	require.Equal(t, startup.StageCatalogLoad, stage)
	require.Equal(t, log.LUTC, log.Flags())
	require.Same(t, stdBuf, log.Writer())
	slog.Info("mercury-log-restored")
	log.Print("mercury-std-restored")
	require.Contains(t, slogBuf.String(), "mercury-log-restored")
	require.Contains(t, stdBuf.String(), "mercury-std-restored")

	// Env placeholder expansion: Kratos env.NewSource(profile.OrgPrefix) feeds ${MERCURY_COLOR} into file.NewSource.
	t.Setenv("PANTHEON_MERCURY_COLOR", "env-blue")
	envConfDir := writeMercuryConfigFile(t, t.TempDir(),
		strings.Replace(
			validMercuryYAML(aesKey, string(cliPriPEM), string(svrCert.CertPEM), math.MaxInt64, 1, 0, "5s", "1s"),
			`  color: "local"`,
			`  color: "${MERCURY_COLOR}"`,
			1,
		),
	)
	ran := false
	err = runCLI([]string{"-conf", envConfDir, "-gamedata", validCatalog}, &stderr, func(logger *slog.Logger) func(context.Context) error {
		require.NotNil(t, logger)
		return func(ctx context.Context) error {
			require.NotNil(t, ctx)
			ran = true
			require.Equal(t, "env-blue", core.Color())
			require.Equal(t, int64(0), core.ServerId())
			require.Equal(t, int64(math.MaxInt64), core.AppConf().FirstUid)
			require.Equal(t, int64(1), core.AppConf().WorkerCount)
			return nil
		}
	})
	require.NoError(t, err)
	require.True(t, ran)
	require.Empty(t, stderr.String())

	// Injected runtime error must return non-startup error with exit code 1.
	runErr := runCLI([]string{"-conf", confDir, "-gamedata", validCatalog}, &stderr, func(*slog.Logger) func(context.Context) error {
		return func(context.Context) error {
			return errors.New("synthetic workshop failure")
		}
	})
	require.ErrorIs(t, runErr, errRuntimeFailed)
	_, hasStage := startup.StageOf(runErr)
	require.False(t, hasStage)
	require.Equal(t, 1, startup.ExitCode(runErr))
}
