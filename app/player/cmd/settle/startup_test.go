package main

import (
	"bytes"
	"errors"
	"flag"
	"log"
	"log/slog"
	"net/url"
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
	require.Equal(t, "settle startup failed stage=catalog_load", report(startup.Fail(startup.StageCatalogLoad, errors.New("raw secret"))))
	require.Equal(t, 1, startup.ExitCode(startup.Fail(startup.StageCatalogLoad, errors.New("raw secret"))))
	require.Equal(t, "settle startup failed stage=arguments", report(startup.Fail(startup.StageArguments, errors.New("raw secret"))))
}

//nolint:paralleltest // mutates gamedata globals, default slog, and stdlib log.
func TestSettleLoadPurchaseGameDataClassificationAndLogRestoration(t *testing.T) {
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

	validCatalog, err := filepath.Abs("../../../../gen/gamedata/json")
	require.NoError(t, err)
	require.NoError(t, loadPurchaseGameData(validCatalog))

	copyBadCatalog := func(t *testing.T, name, productsJSON string) string {
		t.Helper()
		dst := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.CopyFS(dst, os.DirFS(validCatalog)))
		require.NoError(t, os.WriteFile(filepath.Join(dst, "RechargeProduct.json"), []byte(productsJSON), 0o600))
		return dst
	}

	emptyDir := filepath.Join(t.TempDir(), "R62-EMPTY-DIR-SENTINEL")
	require.NoError(t, os.MkdirAll(emptyDir, 0o700))
	missingDir := filepath.Join(t.TempDir(), "R62-MISSING-DIR-SENTINEL")
	emptyPrizeDir := copyBadCatalog(t, "R62-EMPTY-PRIZE-SENTINEL", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":99,"Prize":{}}]`)
	zeroPriceDir := copyBadCatalog(t, "R62-ZERO-PRICE-SENTINEL", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":0,"Prize":{"1":1000}}]`)
	overPriceDir := copyBadCatalog(t, "R62-OVER-PRICE-SENTINEL", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":9223372036854775808,"Prize":{"1":1000}}]`)
	zeroProductDir := copyBadCatalog(t, "R62-ZERO-SKU-SENTINEL", `[{"ID":1,"Name":"Gift","ProductID":0,"Price":99,"Prize":{"1":1000}}]`)

	cases := []struct {
		name      string
		dir       string
		forbidden string
	}{
		{name: "blank_dir", dir: "   "},
		{name: "missing_dir", dir: missingDir, forbidden: "R62-MISSING-DIR-SENTINEL"},
		{name: "empty_dir", dir: emptyDir, forbidden: "R62-EMPTY-DIR-SENTINEL"},
		{name: "empty_prize", dir: emptyPrizeDir, forbidden: "R62-EMPTY-PRIZE-SENTINEL"},
		{name: "zero_price", dir: zeroPriceDir, forbidden: "R62-ZERO-PRICE-SENTINEL"},
		{name: "over_max_int64_price", dir: overPriceDir, forbidden: "R62-OVER-PRICE-SENTINEL"},
		{name: "zero_product_id", dir: zeroProductDir, forbidden: "R62-ZERO-SKU-SENTINEL"},
	}

	for _, tc := range cases {
		loadErr := loadPurchaseGameData(tc.dir)
		require.Error(t, loadErr, tc.name)
		stage, ok := startup.StageOf(loadErr)
		require.True(t, ok, tc.name)
		require.Equal(t, startup.StageCatalogLoad, stage, tc.name)
		require.Equal(t, 1, startup.ExitCode(loadErr), tc.name)
		msg := report(loadErr)
		require.Equal(t, "settle startup failed stage=catalog_load", msg, tc.name)
		require.NotContains(t, loadErr.Error(), "panic", tc.name)
		if tc.forbidden != "" {
			require.NotContains(t, loadErr.Error(), tc.forbidden, tc.name)
			require.NotContains(t, msg, tc.forbidden, tc.name)
		}
	}

	// Valid catalog reload must recover cleanly and logging must remain restored.
	require.NoError(t, loadPurchaseGameData(validCatalog))
	require.Equal(t, log.LUTC, log.Flags())
	require.Equal(t, &stdBuf, log.Writer())
	slog.Info("settle-catalog-restored")
	log.Print("settle-catalog-std-restored")
	require.Contains(t, slogBuf.String(), "settle-catalog-restored")
	require.Contains(t, stdBuf.String(), "settle-catalog-std-restored")

	// Unrelated panics must still classify as startup_panic via startup.Recover.
	var panicErr error
	func() {
		defer startup.Recover(&panicErr)
		panic("unexpected-runtime-boom")
	}()
	stage, ok := startup.StageOf(panicErr)
	require.True(t, ok)
	require.Equal(t, startup.StageStartupPanic, stage)
	require.Equal(t, "settle startup failed stage=startup_panic", report(panicErr))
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

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestSettleRejectedInMultiSIDMode(t *testing.T) {
	pgDSN := (&url.URL{
		Scheme: "postgres",
		User:   url.User("pantheon"),
		Host:   "127.0.0.1:5432",
		Path:   "/pantheon",
	}).String()
	validBC := &conf.Bootstrap{
		Label: &conf.Label{Profile: "prod", Color: "blue"},
		Data: &conf.Data{
			Postgresql: &conf.Data_Postgresql{Database: "pantheon", Source: pgDSN},
			Mongo:      &conf.Data_Mongo{Database: "pantheon", Source: "pantheon@mongo-0/pantheon"},
		},
	}

	// Single-server baseline remains valid.
	require.NoError(t, validateSettleBootstrap(validBC, "delivery-status"))
	require.NoError(t, validateSettleBootstrap(validBC, "init"))

	// Invalid PANTHEON_MULTI_SID fails closed.
	t.Setenv(startup.EnvMultiSID, "0")
	require.ErrorIs(t, validateSettleBootstrap(validBC, "delivery-status"), startup.ErrInvalidMultiSID)
	_, err := execute(t.Context(), nil, validBC, "", "delivery-status", deliveryStatusKey{UID: 17})
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)

	// Multi-SID mode (including SID=1 and SID=7) rejects all settle operations before PG dial.
	ops := []string{
		"init", "authorize", "purchase", "order", "cancel-order", "entitlement",
		"delivery-status", "register", "settle", "cancel", "match", "recover", "worker",
	}
	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)
		for _, op := range ops {
			require.ErrorIs(t, validateSettleBootstrap(validBC, op), startup.ErrMultiSIDForbidden, "sid=%s op=%s", sid, op)
			_, err = execute(t.Context(), nil, validBC, "", op, struct{}{})
			require.ErrorIs(t, err, startup.ErrMultiSIDForbidden, "sid=%s op=%s", sid, op)
		}
	}

	// End-to-end run() fails at stage=config_required without touching PostgreSQL.
	confDir := t.TempDir()
	runPGDSN := (&url.URL{
		Scheme: "postgres",
		User:   url.User("pantheon"),
		Host:   "127.0.0.1:1",
		Path:   "/pantheon",
	}).String()
	confYAML := "label:\n  profile: prod\n  color: blue\ndata:\n  postgresql:\n    database: pantheon\n    source: " +
		runPGDSN + "\n  mongo:\n    database: pantheon\n    source: pantheon@mongo-0/pantheon\n"
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(confYAML), 0o600))
	var out bytes.Buffer
	err = run("delivery-status", confDir, "", strings.NewReader(`{"uid":17}`), &out)
	require.Error(t, err)
	require.Empty(t, out.String())
	require.Equal(t, "settle startup failed stage=config_required", report(err))
}
