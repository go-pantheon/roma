package main

import (
	"bytes"
	"errors"
	"flag"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

func TestSettleReportPreservesBusinessErrorsAndFormatsStartupStages(t *testing.T) {
	t.Parallel()

	require.Equal(t, "invalid request", report(errInput))
	require.Equal(t, "conflict", report(settlement.ErrConflict))
	require.Equal(t, "conflict", report(rechargeerrs.ErrConflict))
	require.Equal(t, "pending", report(settlement.ErrPending))
	require.Equal(t, "cancelled", report(settlement.ErrCancelled))
	require.Equal(t, "arbitration required", report(settlement.ErrArbitration))
	require.Equal(t, "not found or unconfirmed", report(settlement.ErrNotFound))
	require.Equal(t, "not found or unconfirmed", report(rechargeerrs.ErrNotFound))
	require.Equal(t, "unconfirmed; query the original transaction or match ID", report(errors.New("db timeout")))

	require.Equal(t, "settle startup failed stage=config_load", report(startup.Fail(startup.StageConfigLoad, errors.New("raw secret"))))
	require.Equal(t, "settle startup failed stage=config_scan", report(startup.Fail(startup.StageConfigScan, errors.New("raw secret"))))
	require.Equal(t, "settle startup failed stage=config_required", report(startup.Fail(startup.StageConfigRequired, errors.New("raw secret"))))
	require.Equal(t, "settle startup failed stage=config_close", report(startup.Fail(startup.StageConfigClose, errors.New("raw secret"))))
	require.Equal(t, "settle startup failed stage=arguments", report(startup.Fail(startup.StageArguments, errors.New("raw secret"))))
}

//nolint:paralleltest // mutates process env, default slog, and stdlib log.
func TestSettleConfigSnapshotValidationAndLogRestoration(t *testing.T) {
	t.Setenv("PANTHEON_PROFILE", "DEV")
	t.Setenv("PANTHEON_COLOR", "blue")
	t.Setenv("PANTHEON_POSTGRES_SOURCE", "postgresql://pantheon:pw@127.0.0.1:5432/pantheon")
	t.Setenv("PANTHEON_POSTGRES_DATABASE", "pantheon")
	t.Setenv("PANTHEON_POSTGRES_DIAL_TIMEOUT", "5s")
	t.Setenv("PANTHEON_MONGO_SOURCE", "pantheon:pw@127.0.0.1:27017/pantheon")
	t.Setenv("PANTHEON_MONGO_DATABASE", "pantheon")
	t.Setenv("PANTHEON_MONGO_DIAL_TIMEOUT", "5s")
	t.Setenv("PANTHEON_REDIS_DIAL_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_READ_TIMEOUT", "2s")
	t.Setenv("PANTHEON_REDIS_WRITE_TIMEOUT", "2s")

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

	var bc conf.Bootstrap
	require.NoError(t, loadSettleConfig("../../configs.tmpl", &bc))
	require.NoError(t, validateSettleBootstrap(&bc, "init"))
	require.NoError(t, validateSettleBootstrap(&bc, "recover"))

	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("settle-normal-log")
	log.Print("settle-std-log")
	require.Contains(t, slogBuf.String(), "settle-normal-log")
	require.Contains(t, stdBuf.String(), "settle-std-log")

	// Missing mongo source must fail before pg.NewPool on evidence-backed ops.
	bc.Data.Mongo.Source = ""
	require.NoError(t, validateSettleBootstrap(&bc, "init"))
	require.Error(t, validateSettleBootstrap(&bc, "recover"))

	// Invalid PANTHEON_PAYMENT_DELIVERY must fail config_required before pg.NewPool
	// on write/normal ops, while read-only delivery-status bypasses the delivery flag.
	t.Setenv("PANTHEON_PAYMENT_DELIVERY", "invalid")
	require.Error(t, validateSettleBootstrap(&bc, "init"))
	require.NoError(t, validateSettleBootstrap(&bc, "delivery-status"))

	// Local catalog recovery must return nil lookup instead of panicking on missing dir.
	require.Nil(t, loadCatalogItemMaxLookup(filepath.Join(t.TempDir(), "missing")))
}

func TestSettleInitFailsOfflineBeforePGNewPool(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "settle-startup-helper" {
		os.Args = append([]string{"settle"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}
	t.Parallel()

	binary, err := os.Executable()
	require.NoError(t, err)

	loadDir := t.TempDir()
	const loadSentinel = "R57-SETTLE-LOAD-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(loadDir, "config.yaml"),
		[]byte("password: "+loadSentinel+"\nsource: postgresql://u:pass@127.0.0.1:1/db\nbroken: [\n"), 0o600))

	scanDir := t.TempDir()
	const scanSentinel = "R57-SETTLE-SCAN-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(scanDir, "config.yaml"),
		[]byte("data: \""+scanSentinel+"\"\n"), 0o600))

	reqDir := t.TempDir()
	const reqSentinel = "R57-SETTLE-REQ-SECRET"
	require.NoError(t, os.WriteFile(filepath.Join(reqDir, "config.yaml"),
		[]byte("label:\n  node: \""+reqSentinel+"\"\n"), 0o600))

	emptyDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(emptyDir, "config.yaml"), []byte("{}\n"), 0o600))

	badDSNDir := t.TempDir()
	const badDSNSentinel = "R57-SETTLE-BAD-DSN-MARKER"
	require.NoError(t, os.WriteFile(filepath.Join(badDSNDir, "config.yaml"), []byte(`label:
  profile: "DEV"
  color: "local"
data:
  postgresql:
    source: "://invalid-dsn-`+badDSNSentinel+`"
    database: "pantheon"
  mongo:
    database: "pantheon"
`), 0o600))

	cases := []struct {
		name      string
		args      []string
		stdin     string
		wantCode  int
		wantStage string
		forbidden []string
	}{
		{
			name:      "config_load",
			args:      []string{"-conf", loadDir, "init"},
			stdin:     "{}\n",
			wantCode:  1,
			wantStage: startup.StageConfigLoad,
			forbidden: []string{loadSentinel, loadDir, "postgresql://", "panic"},
		},
		{
			name:      "config_scan",
			args:      []string{"-conf", scanDir, "init"},
			stdin:     "{}\n",
			wantCode:  1,
			wantStage: startup.StageConfigScan,
			forbidden: []string{scanSentinel, scanDir, "panic"},
		},
		{
			name:      "config_required_empty",
			args:      []string{"-conf", emptyDir, "init"},
			stdin:     "{}\n",
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{emptyDir, "panic"},
		},
		{
			name:      "config_required_partial",
			args:      []string{"-conf", reqDir, "init"},
			stdin:     "{}\n",
			wantCode:  1,
			wantStage: startup.StageConfigRequired,
			forbidden: []string{reqSentinel, reqDir, "panic"},
		},
		{
			name:      "invalid_pg_dsn_dependency_init",
			args:      []string{"-conf", badDSNDir, "init"},
			stdin:     "{}\n",
			wantCode:  1,
			wantStage: startup.StageDependencyInit,
			forbidden: []string{badDSNSentinel, badDSNDir, "unconfirmed", "panic"},
		},
		{
			name:      "invalid_flag",
			args:      []string{"-bad=R57-SETTLE-ARG-SECRET", "init"},
			stdin:     "{}\n",
			wantCode:  2,
			wantStage: startup.StageArguments,
			forbidden: []string{"R57-SETTLE-ARG-SECRET", "bad", "panic"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmdArgs := append([]string{"-test.run=^TestSettleInitFailsOfflineBeforePGNewPool$", "--", "settle-startup-helper"}, tc.args...)
			cmd := exec.CommandContext(t.Context(), binary, cmdArgs...) // #nosec G204 -- Re-exec this test binary with private fixtures.
			cmd.Env = []string{}
			cmd.Stdin = strings.NewReader(tc.stdin)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, tc.wantCode, exitErr.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "settle startup failed stage="+tc.wantStage+"\n", stderr.String())
			for _, bad := range tc.forbidden {
				require.NotContains(t, stderr.String(), bad)
			}
		})
	}

	for _, flagArg := range []string{"-h", "--help"} {
		t.Run("help_"+flagArg, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestSettleInitFailsOfflineBeforePGNewPool$", "--", "settle-startup-helper", flagArg) // #nosec G204 -- Re-exec this test binary with fixed help flag.
			cmd.Env = []string{}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run())
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), settleUsage)
			require.Contains(t, stderr.String(), "-conf")
			require.Contains(t, stderr.String(), "-gamedata")
		})
	}
}
