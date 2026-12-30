//go:build localpostgres

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/stretchr/testify/require"
)

func execSettleLocalPGHelper(t *testing.T, args []string, stdin string, extraEnv ...string) (string, string, int) {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)

	cmdArgs := append([]string{"-test.run=^TestSettlePurchaseCatalogLoadAndReadOnlyChecksLocalPostgres$", "--", "settle-localpg-helper"}, args...)
	cmd := exec.CommandContext(t.Context(), binary, cmdArgs...) // #nosec G204 -- Re-exec this test binary with isolated temp fixtures.
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	return stdout.String(), stderr.String(), exitErr.ExitCode()
}

func assertTableCount(t *testing.T, ctx context.Context, db *pg.DB, query string, want int64) {
	t.Helper()
	var got int64
	require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got))
	require.Equal(t, want, got, "query=%s", query)
}

//nolint:paralleltest // starts private PostgreSQL 19 instance and executes real settle CLI subprocesses.
func TestSettlePurchaseCatalogLoadAndReadOnlyChecksLocalPostgres(t *testing.T) {
	if flag.NArg() >= 2 && flag.Arg(0) == "settle-localpg-helper" {
		os.Args = append([]string{"settle"}, flag.Args()[1:]...)
		main()
		os.Exit(0)
	}

	adminDB, socketDir := localSettleSocketDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	// Production profile matches the initialized scope without real store credentials
	// (GooglePlay leaves googleCli nil, so NewRechargeDomain succeeds and hits
	// loadPurchaseGameData before VerifyRecharge).
	scope, err := settlement.DeliveryScope("PROD", "blue", "player")
	require.NoError(t, err)
	require.NoError(t, pkg.EnsureOrders(adminDB))
	require.NoError(t, settlement.Init(ctx, adminDB, scope))

	adminCfgDir := writeSettleTestConfig(t, socketDir, "fixture", "PROD", "blue", "player")
	validCatalog, err := filepath.Abs("../../../../gen/gamedata/json")
	require.NoError(t, err)

	// Authorize one pending order and one cancelled order via the formal settle CLI.
	pendingAuthPayload := `{"uid":42,"store":"GooglePlay","transaction":"tx-r62-pending","product":1}`
	stdout, stderr, code := execSettleLocalPGHelper(t, []string{"-conf", adminCfgDir, "authorize"}, pendingAuthPayload, "PANTHEON_PAYMENT_DELIVERY=1")
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stdout, `"state":"pending"`)

	cancelledAuthPayload := `{"uid":42,"store":"GooglePlay","transaction":"tx-r62-cancelled","product":1}`
	stdout, stderr, code = execSettleLocalPGHelper(t, []string{"-conf", adminCfgDir, "authorize"}, cancelledAuthPayload, "PANTHEON_PAYMENT_DELIVERY=1")
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	stdout, stderr, code = execSettleLocalPGHelper(t, []string{"-conf", adminCfgDir, "cancel-order"}, cancelledAuthPayload, "PANTHEON_PAYMENT_DELIVERY=1")
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stdout, `"state":"cancelled"`)

	makeMutatedCatalog := func(t *testing.T, dirName, productsJSON string) string {
		t.Helper()
		dst := filepath.Join(t.TempDir(), dirName)
		require.NoError(t, os.CopyFS(dst, os.DirFS(validCatalog)))
		require.NoError(t, os.WriteFile(filepath.Join(dst, "RechargeProduct.json"), []byte(productsJSON), 0o600))
		return dst
	}

	missingDir := filepath.Join(t.TempDir(), "R62-PG-MISSING-CATALOG-SECRET")
	emptyDir := filepath.Join(t.TempDir(), "R62-PG-EMPTY-CATALOG-SECRET")
	require.NoError(t, os.MkdirAll(emptyDir, 0o700))
	emptyPrizeDir := makeMutatedCatalog(t, "R62-PG-EMPTY-PRIZE-SECRET", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":99,"Prize":{}}]`)
	zeroPriceDir := makeMutatedCatalog(t, "R62-PG-ZERO-PRICE-SECRET", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":0,"Prize":{"1":1000}}]`)
	overPriceDir := makeMutatedCatalog(t, "R62-PG-OVER-PRICE-SECRET", `[{"ID":1,"Name":"Gift","ProductID":1,"Price":9223372036854775808,"Prize":{"1":1000}}]`)
	zeroProductDir := makeMutatedCatalog(t, "R62-PG-ZERO-SKU-SECRET", `[{"ID":1,"Name":"Gift","ProductID":0,"Price":99,"Prize":{"1":1000}}]`)

	purchasePayload := `{"uid":42,"store":"GooglePlay","transaction":"tx-r62-pending","product":1,"receipt":"synthetic-google-receipt"}`
	badCases := []struct {
		name      string
		dir       string
		forbidden string
	}{
		{name: "missing_dir", dir: missingDir, forbidden: "R62-PG-MISSING-CATALOG-SECRET"},
		{name: "empty_dir", dir: emptyDir, forbidden: "R62-PG-EMPTY-CATALOG-SECRET"},
		{name: "empty_prize", dir: emptyPrizeDir, forbidden: "R62-PG-EMPTY-PRIZE-SECRET"},
		{name: "zero_price", dir: zeroPriceDir, forbidden: "R62-PG-ZERO-PRICE-SECRET"},
		{name: "over_max_int64_price", dir: overPriceDir, forbidden: "R62-PG-OVER-PRICE-SECRET"},
		{name: "zero_product_id", dir: zeroProductDir, forbidden: "R62-PG-ZERO-SKU-SECRET"},
	}

	for _, tc := range badCases {
		stdout, stderr, code = execSettleLocalPGHelper(
			t,
			[]string{"-conf", adminCfgDir, "-gamedata", tc.dir, "purchase"},
			purchasePayload,
			"PANTHEON_PAYMENT_DELIVERY=1",
		)
		require.Equal(t, 1, code, "case=%s stdout=%q stderr=%q", tc.name, stdout, stderr)
		require.Empty(t, stdout, "case=%s", tc.name)
		require.Equal(t, "settle startup failed stage=catalog_load\n", stderr, "case=%s", tc.name)
		for _, bad := range []string{tc.forbidden, tc.dir, socketDir, "tx-r62-pending", "startup_panic", "panic:", "goroutine ", "gamedata", "RechargeProduct", "no such file", "INFO"} {
			require.NotContains(t, stderr, bad, "case=%s", tc.name)
		}

		// Verify DB state is untouched: intent stays pending with NULL digest, zero orders/outbox/deliveries inserted.
		var state string
		var digest *string
		require.NoError(t, adminDB.QueryRowContext(ctx,
			`SELECT state, digest FROM payment_intents WHERE store='GooglePlay' AND trans_id='tx-r62-pending'`,
		).Scan(&state, &digest), "case=%s", tc.name)
		require.Equal(t, "pending", state, "case=%s", tc.name)
		require.Nil(t, digest, "case=%s", tc.name)
		assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM orders`, 0)
		assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM settlement_outbox`, 0)
		assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM payment_deliveries`, 0)
	}

	// Positive catalog contrast under the same PROD scope without Google credentials:
	// valid catalog passes loadPurchaseGameData and reaches VerifyRecharge (ErrApiVerify -> unconfirmed),
	// NOT stage=catalog_load and NOT stage=startup_panic, with zero writes.
	stdout, stderr, code = execSettleLocalPGHelper(
		t,
		[]string{"-conf", adminCfgDir, "-gamedata", validCatalog, "purchase"},
		purchasePayload,
		"PANTHEON_PAYMENT_DELIVERY=1",
	)
	require.Equal(t, 1, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Empty(t, stdout)
	require.True(t, strings.HasSuffix(stderr, "unconfirmed; query the original transaction or match ID\n"), "stderr=%q", stderr)
	require.NotContains(t, stderr, "catalog_load")
	require.NotContains(t, stderr, "startup_panic")
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM orders`, 0)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM settlement_outbox`, 0)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM payment_deliveries`, 0)

	// Order status checks must still execute before catalog loading:
	// a cancelled order fails with "cancelled" even when -gamedata points to a missing dir.
	cancelledPurchasePayload := `{"uid":42,"store":"GooglePlay","transaction":"tx-r62-cancelled","product":1,"receipt":"synthetic-google-receipt"}`
	stdout, stderr, code = execSettleLocalPGHelper(
		t,
		[]string{"-conf", adminCfgDir, "-gamedata", missingDir, "purchase"},
		cancelledPurchasePayload,
		"PANTHEON_PAYMENT_DELIVERY=1",
	)
	require.Equal(t, 1, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Empty(t, stdout)
	require.True(t, strings.HasSuffix(stderr, "cancelled\n"), "stderr=%q", stderr)
	require.NotContains(t, stderr, "catalog_load")

	// Read-only delivery-status must preserve graceful degradation on missing catalog.
	stdout, stderr, code = execSettleLocalPGHelper(
		t,
		[]string{"-conf", adminCfgDir, "-gamedata", missingDir, "delivery-status"},
		`{"uid":42}`,
		"PANTHEON_PAYMENT_DELIVERY=invalid",
	)
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.NotContains(t, stderr, "R62-PG-MISSING-CATALOG-SECRET")
	require.NotContains(t, stderr, "catalog_load")
	require.NotContains(t, stderr, "startup_panic")
	var diagRep settlement.DeliveryStatusReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &diagRep))
	require.False(t, diagRep.CatalogChecked)
	require.Equal(t, int64(0), diagRep.PendingCount)

	// Verify read-only manual runbook SQL privileges: a pure SELECT role on
	// settlement_scope + respective tables can execute delivery-status, order, and entitlement.
	pay := payments{db: adminDB, scope: scope, deliver: true}
	_, err = pay.change(ctx, intent{orderKey{UID: 42, Store: string(pkg.StoreApple), Transaction: "tx-r62-settled"}, 1}, false)
	require.NoError(t, err)
	require.NoError(t, pay.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreApple, "tx-r62-settled", 42, 1, 99, map[int64]uint64{1: 1000})))
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM orders`, 1)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM settlement_outbox`, 1)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM payment_deliveries`, 1)

	// A bad catalog on an already-settled order also yields exact single-line stage=catalog_load
	// and preserves the settled state without writing new rows.
	settledPurchasePayload := `{"uid":42,"store":"AppleAppStore","transaction":"tx-r62-settled","product":1,"receipt":"synthetic-apple-receipt"}`
	stdout, stderr, code = execSettleLocalPGHelper(
		t,
		[]string{"-conf", adminCfgDir, "-gamedata", missingDir, "purchase"},
		settledPurchasePayload,
		"PANTHEON_PAYMENT_DELIVERY=1",
	)
	require.Equal(t, 1, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Empty(t, stdout)
	require.Equal(t, "settle startup failed stage=catalog_load\n", stderr)
	var settledState string
	require.NoError(t, adminDB.QueryRowContext(ctx,
		`SELECT state FROM payment_intents WHERE store='AppleAppStore' AND trans_id='tx-r62-settled'`,
	).Scan(&settledState))
	require.Equal(t, "settled", settledState)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM orders`, 1)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM settlement_outbox`, 1)
	assertTableCount(t, ctx, adminDB, `SELECT count(*) FROM payment_deliveries`, 1)

	_, err = adminDB.ExecContext(ctx, `CREATE ROLE runbook_ro LOGIN`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `REVOKE ALL ON SCHEMA public FROM PUBLIC`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `GRANT USAGE ON SCHEMA public TO runbook_ro`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `GRANT SELECT ON settlement_scope, payment_deliveries, payment_intents, orders TO runbook_ro`)
	require.NoError(t, err)
	roCfgDir := writeSettleTestConfig(t, socketDir, "runbook_ro", "PROD", "blue", "player")

	stdout, stderr, code = execSettleLocalPGHelper(t, []string{"-conf", roCfgDir, "-gamedata", validCatalog, "delivery-status"}, `{"uid":42}`)
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stdout, `"pending_count":1`)
	require.Contains(t, stdout, `"frozen_ok":true`)

	stdout, stderr, code = execSettleLocalPGHelper(t, []string{"-conf", roCfgDir, "order"}, `{"uid":42,"store":"GooglePlay","transaction":"tx-r62-pending"}`)
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stdout, `"state":"pending"`)

	stdout, stderr, code = execSettleLocalPGHelper(t, []string{"-conf", roCfgDir, "entitlement"}, `{"uid":42,"store":"AppleAppStore","transaction":"tx-r62-settled"}`)
	require.Equal(t, 0, code, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stdout, `"product_id":1`)
	require.Contains(t, stdout, `"cents":99`)
	require.Contains(t, stdout, `"prize":{"1":1000}`)
	require.NotContains(t, stdout, "digest")
}
