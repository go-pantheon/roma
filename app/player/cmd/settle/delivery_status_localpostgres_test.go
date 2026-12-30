//go:build localpostgres

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// localSettleSocketDB starts an isolated local PostgreSQL 19 instance on a
// private Unix socket directory and returns both the admin DB and socket dir.
func localSettleSocketDB(t *testing.T) (*pg.DB, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "settle-diag-")
	require.NoError(t, err)
	runCmd := func(cmd *exec.Cmd) {
		t.Helper()
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s: %s", cmd.Path, out)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(dir, "postmaster.pid")); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			runCmd(exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-w", "-m", "fast", "stop"))
		} else {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		require.NoError(t, os.RemoveAll(dir))
	})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	runCmd(exec.CommandContext(ctx, "initdb", "-D", ".", "-U", "fixture", "--no-sync", "--auth-local=trust",
		"--auth-host=reject", "--locale=C", "--encoding=UTF8"))
	runCmd(exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-l", "test.log", "-w", "-o",
		"-F -c listen_addresses= -c unix_socket_directories=. -p 5432", "start"))

	cfg, err := pgxpool.ParseConfig("host=" + dir + " port=5432 dbname=postgres user=fixture sslmode=disable pool_max_conns=8")
	require.NoError(t, err)
	cfg.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pg.NewDB(pool), dir
}

func writeSettleTestConfig(t *testing.T, socketDir, user, profileName, color, mongoDB string) string {
	t.Helper()
	cfgDir := t.TempDir()
	dsn := "host=" + socketDir + " port=5432 dbname=postgres user=" + user + " sslmode=disable"
	content := "label:\n" +
		"  profile: \"" + profileName + "\"\n" +
		"  color: \"" + color + "\"\n" +
		"data:\n" +
		"  postgresql:\n" +
		"    source: \"" + dsn + "\"\n" +
		"    database: \"postgres\"\n" +
		"  mongo:\n" +
		"    database: \"" + mongoDB + "\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(content), 0o600))
	return cfgDir
}

func invokeDeliveryStatusCLI(t *testing.T, cfgDir, catalogDir, payload string) (settlement.DeliveryStatusReport, string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runCLI([]string{"-conf", cfgDir, "-gamedata", catalogDir, "delivery-status"}, strings.NewReader(payload), &out)
	if err != nil {
		return settlement.DeliveryStatusReport{}, out.String(), err
	}
	var rep settlement.DeliveryStatusReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
	return rep, out.String(), nil
}

//nolint:paralleltest // mutates PANTHEON_PAYMENT_DELIVERY env and gamedata globals
func TestSettleDeliveryStatusReadOnlyRoleAndScenarios(t *testing.T) {
	adminDB, socketDir := localSettleSocketDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	scope, err := settlement.DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	require.NoError(t, pkg.EnsureOrders(adminDB))
	require.NoError(t, settlement.Init(ctx, adminDB, scope))

	// Create a strict SELECT-only role with zero write/UPDATE/INSERT/DELETE/DDL privileges.
	_, err = adminDB.ExecContext(ctx, `CREATE ROLE diag_ro LOGIN`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `REVOKE ALL ON SCHEMA public FROM PUBLIC`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `GRANT USAGE ON SCHEMA public TO diag_ro`)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `GRANT SELECT ON settlement_scope, payment_deliveries TO diag_ro`)
	require.NoError(t, err)

	roCfg, err := pgxpool.ParseConfig("host=" + socketDir + " port=5432 dbname=postgres user=diag_ro sslmode=disable pool_max_conns=4")
	require.NoError(t, err)
	roCfg.ConnConfig.Fallbacks = nil
	roPool, err := pgxpool.NewWithConfig(ctx, roCfg)
	require.NoError(t, err)
	t.Cleanup(roPool.Close)
	roDB := pg.NewDB(roPool)

	// Prove diag_ro cannot open the write/ack DeliveryStore or mutate payment_deliveries.
	_, err = settlement.OpenDelivery(ctx, roDB, scope)
	require.Error(t, err)
	_, err = roDB.ExecContext(ctx, `DELETE FROM payment_deliveries`)
	require.Error(t, err)

	// Seed real settled orders via formal settlement payment path:
	// - UID 42 seq 1: delivered order with item 99999 (removed/unknown in current catalog) + valid proof
	// - UID 42 seq 2: poison pending head (item 3 count=101 > max=100)
	// - UID 42 seq 3: healthy pending later order (item 1 count=1000)
	// - UID 77 seq 4: corrupt pending head (tampered digest)
	// - UID 77 seq 5: healthy pending later order
	// - UID 77 seq 6: delivered order with broken digest (proof_conflict)
	// - UID 99 seq 7: healthy pending order for another player (cross-UID isolation)
	pay := payments{db: adminDB, scope: scope, deliver: true}
	seedOrder := func(uid int64, store pkg.Store, txID string, product, cents int64, prize map[int64]uint64) {
		t.Helper()
		_, chErr := pay.change(ctx, intent{orderKey{UID: uid, Store: string(store), Transaction: txID}, product}, false)
		require.NoError(t, chErr)
		require.NoError(t, pay.InsertIfAbsent(ctx, verifiedOrder(store, txID, uid, product, cents, prize)))
	}

	seedOrder(42, pkg.StoreGoogle, "tx-done-secret-42", 1, 99, map[int64]uint64{99999: 5})
	seedOrder(42, pkg.StoreGoogle, "tx-poison-secret-42", 1, 99, map[int64]uint64{3: 101})
	seedOrder(42, pkg.StoreApple, "tx-later-secret-42", 2, 999, map[int64]uint64{1: 1000})
	seedOrder(77, pkg.StoreGoogle, "tx-corrupt-head-77", 1, 99, map[int64]uint64{1: 100})
	seedOrder(77, pkg.StoreApple, "tx-later-good-77", 1, 99, map[int64]uint64{1: 200})
	seedOrder(77, pkg.StoreGoogle, "tx-conflict-done-77", 1, 99, map[int64]uint64{1: 300})
	seedOrder(99, pkg.StoreApple, "tx-other-uid-99", 1, 99, map[int64]uint64{1: 1000})

	// Acknowledge UID 42 seq 1 and UID 77 seq 6 via formal DeliveryStore, then tamper UID 77 seq 4 & seq 6 digests.
	adminStore, err := settlement.OpenDelivery(ctx, adminDB, scope)
	require.NoError(t, err)
	done42, err := adminStore.NextPending(ctx, 42)
	require.NoError(t, err)
	require.NotNil(t, done42)
	proof42 := settlement.DeliveryProof{
		Order:        *done42,
		Version:      9,
		Epoch:        2,
		BootID:       "boot-secret-42",
		ActivationID: "act-secret-42",
	}
	require.NoError(t, adminStore.Ack(ctx, proof42))
	// Normal idempotent re-Ack succeeds with identical proof.
	require.NoError(t, adminStore.Ack(ctx, proof42))

	// Ack UID 77 seq 6 directly after advancing or updating state/proof cleanly via SQL fixture for corrupt tests.
	_, err = adminDB.ExecContext(ctx, `UPDATE payment_deliveries
SET state='delivered', delivered_at=now(), proof_version=4, proof_epoch=1,
    proof_boot_id='boot-77', proof_activation_id='act-77', digest='tampered-delivered-digest'
WHERE scope=$1 AND store='GooglePlay' AND trans_id='tx-conflict-done-77'`, scope)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `UPDATE payment_deliveries
SET digest='tampered-head-digest'
WHERE scope=$1 AND store='GooglePlay' AND trans_id='tx-corrupt-head-77'`, scope)
	require.NoError(t, err)

	var beforeDigestSum string
	require.NoError(t, adminDB.QueryRowContext(ctx,
		`SELECT string_agg(seq::text || ':' || state || ':' || digest, ',' ORDER BY seq) FROM payment_deliveries`,
	).Scan(&beforeDigestSum))

	cfgDir := writeSettleTestConfig(t, socketDir, "diag_ro", "prod", "blue", "player")
	wrongScopeDir := writeSettleTestConfig(t, socketDir, "diag_ro", "prod", "green", "player")
	catalogDir := filepath.Join("..", "..", "..", "..", "gen", "gamedata", "json")
	const badCatalogSentinel = "R59-SECRET-BAD-CATALOG-PATH"
	missingCatalogDir := filepath.Join(t.TempDir(), badCatalogSentinel)

	// Delivery-status must bypass PANTHEON_PAYMENT_DELIVERY even when set to "0" or an invalid value.
	for _, flagVal := range []string{"0", "invalid-flag-value"} {
		t.Setenv(settlement.DeliveryEnv, flagVal)
		rep, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":42,"store":"AppleAppStore","transaction":"tx-later-secret-42"}`)
		require.NoError(t, err, raw)
		require.True(t, rep.CatalogChecked)
		require.EqualValues(t, 2, rep.PendingCount)
		require.NotNil(t, rep.Head)
		require.Equal(t, settlement.DeliveryDiagBlockedPrize, rep.Head.Status)
		require.Equal(t, settlement.PrizeDiagExceedsItemMax, rep.Head.PrizeStatus)
		require.True(t, rep.Head.Blocked)
		require.NotNil(t, rep.Order)
		require.True(t, rep.Order.Found)
		require.Equal(t, settlement.DeliveryDiagBlockedBehindHead, rep.Order.Status)
		require.True(t, rep.Order.BlockedByHead)
		require.NotNil(t, rep.Head.Seq)
		require.NotNil(t, rep.Order.HeadSeq)
		require.Equal(t, *rep.Head.Seq, *rep.Order.HeadSeq)
		require.NotContains(t, raw, "tx-poison-secret-42")
		require.NotContains(t, raw, "tx-later-secret-42")
		require.NotContains(t, raw, scope)
	}

	// Delivered valid proof for UID 42 survives both current catalog (unknown item 99999) and missing catalog.
	for _, catDir := range []string{catalogDir, missingCatalogDir} {
		rep, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catDir, `{"uid":42,"store":"GooglePlay","transaction":"tx-done-secret-42"}`)
		require.NoError(t, err, raw)
		require.NotNil(t, rep.Order)
		require.Equal(t, settlement.DeliveryDiagDelivered, rep.Order.Status)
		require.True(t, rep.Order.ProofValid)
		require.EqualValues(t, 9, rep.Order.ProofVersion)
		require.EqualValues(t, 2, rep.Order.ProofEpoch)
		require.NotContains(t, raw, "tx-done-secret-42")
		require.NotContains(t, raw, "boot-secret-42")
		require.NotContains(t, raw, "act-secret-42")
	}

	// Corrupt head for UID 77 must not mask later healthy pending order or delivered proof_conflict.
	rep77Later, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":77,"store":"AppleAppStore","transaction":"tx-later-good-77"}`)
	require.NoError(t, err, raw)
	require.NotNil(t, rep77Later.Head)
	require.Equal(t, settlement.DeliveryDiagCorruptRow, rep77Later.Head.Status)
	require.False(t, rep77Later.Head.FrozenOK)
	require.NotNil(t, rep77Later.Order)
	require.True(t, rep77Later.Order.Found)
	require.True(t, rep77Later.Order.FrozenOK)
	require.Equal(t, settlement.DeliveryDiagBlockedBehindHead, rep77Later.Order.Status)

	rep77Conflict, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":77,"store":"GooglePlay","transaction":"tx-conflict-done-77"}`)
	require.NoError(t, err, raw)
	require.NotNil(t, rep77Conflict.Order)
	require.Equal(t, settlement.DeliveryDiagProofConflict, rep77Conflict.Order.Status)
	require.False(t, rep77Conflict.Order.ProofValid)

	// Missing catalog degrades pending check cleanly to pending_catalog_unknown without leaking path to stdout or logs.
	var logBuf bytes.Buffer
	prevSlog := slog.Default()
	prevOut := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	log.SetOutput(&logBuf)
	rep77NoCat, raw, err := invokeDeliveryStatusCLI(t, cfgDir, missingCatalogDir, `{"uid":77,"store":"AppleAppStore","transaction":"tx-later-good-77"}`)
	slog.SetDefault(prevSlog)
	log.SetOutput(prevOut)
	require.NoError(t, err, raw)
	require.False(t, rep77NoCat.CatalogChecked)
	require.Equal(t, settlement.DeliveryDiagCorruptRow, rep77NoCat.Head.Status)
	require.Equal(t, settlement.DeliveryDiagPendingCatalogUnknown, rep77NoCat.Order.Status)
	require.Equal(t, settlement.PrizeDiagCatalogUnknown, rep77NoCat.Order.PrizeStatus)
	require.NotContains(t, raw, badCatalogSentinel)
	require.NotContains(t, logBuf.String(), badCatalogSentinel)

	// UID-only query works cleanly for UID 99; cross-UID query for UID 99's order under UID 42 returns not_found.
	rep99, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":99}`)
	require.NoError(t, err, raw)
	require.EqualValues(t, 1, rep99.PendingCount)
	require.NotNil(t, rep99.Head)
	require.Equal(t, settlement.DeliveryDiagPending, rep99.Head.Status)
	require.Nil(t, rep99.Order)

	repCross, raw, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":42,"store":"AppleAppStore","transaction":"tx-other-uid-99"}`)
	require.NoError(t, err, raw)
	require.NotNil(t, repCross.Order)
	require.False(t, repCross.Order.Found)
	require.Equal(t, settlement.DeliveryDiagNotFound, repCross.Order.Status)
	require.NotContains(t, raw, "tx-other-uid-99")

	// Wrong scope must fail with ErrConflict ("conflict") and zero output.
	_, rawWrong, err := invokeDeliveryStatusCLI(t, wrongScopeDir, catalogDir, `{"uid":42}`)
	require.ErrorIs(t, err, settlement.ErrConflict)
	require.Empty(t, rawWrong)
	require.Equal(t, "conflict", report(err))

	// Confirm zero rows were modified by all read-only queries.
	var afterDigestSum string
	require.NoError(t, adminDB.QueryRowContext(ctx,
		`SELECT string_agg(seq::text || ':' || state || ':' || digest, ',' ORDER BY seq) FROM payment_deliveries`,
	).Scan(&afterDigestSum))
	require.Equal(t, beforeDigestSum, afterDigestSum)

	// Counterexample on raw schema: seq=0 and negative seq corrupt heads must block healthy later seq=8 order
	// (matching NextPending ORDER BY seq ASC stopping on non-positive seq), while leaving same-row and delivered unaffected.
	seedOrder(88, pkg.StoreGoogle, "tx-uid88-seq8", 1, 99, map[int64]uint64{1: 500})
	seedOrder(88, pkg.StoreApple, "tx-uid88-done", 1, 99, map[int64]uint64{1: 500})
	// Ack tx-uid88-done cleanly by setting seq=8 on tx-uid88-seq8 and acking tx-uid88-done via formal DeliveryStore after ordering.
	done88 := settlement.Delivery{
		Scope:   scope,
		Store:   string(pkg.StoreApple),
		TransID: "tx-uid88-done",
		UID:     88,
		Seq:     9,
		Product: 1,
		Cents:   99,
		Prize:   map[int64]uint64{1: 500},
	}
	_, err = adminDB.ExecContext(ctx, `UPDATE payment_deliveries SET seq=8 WHERE scope=$1 AND store='GooglePlay' AND trans_id='tx-uid88-seq8'`, scope)
	require.NoError(t, err)
	_, err = adminDB.ExecContext(ctx, `UPDATE payment_deliveries SET seq=9 WHERE scope=$1 AND store='AppleAppStore' AND trans_id='tx-uid88-done'`, scope)
	require.NoError(t, err)
	require.NoError(t, adminStore.Ack(ctx, settlement.DeliveryProof{
		Order:        done88,
		Version:      3,
		Epoch:        1,
		BootID:       "boot-88",
		ActivationID: "act-88",
	}))

	_, err = adminDB.ExecContext(ctx, `INSERT INTO payment_deliveries(seq,scope,store,trans_id,uid,product,cents,prize,digest,state)
VALUES (0,$1,'GooglePlay','tx-uid88-seq0',88,1,99,'{"1":100}'::jsonb,'corrupt-seq0-digest','pending')`, scope)
	require.NoError(t, err)

	// Confirm real NextPending actually stops with ErrConflict on seq=0 head.
	_, err = adminStore.NextPending(ctx, 88)
	require.ErrorIs(t, err, settlement.ErrConflict)

	rep88Later, raw88Later, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":88,"store":"GooglePlay","transaction":"tx-uid88-seq8"}`)
	require.NoError(t, err, raw88Later)
	require.NotNil(t, rep88Later.Head)
	require.NotNil(t, rep88Later.Head.Seq)
	require.EqualValues(t, 0, *rep88Later.Head.Seq)
	require.Equal(t, settlement.DeliveryDiagCorruptRow, rep88Later.Head.Status)
	require.True(t, rep88Later.Head.Blocked)
	require.NotNil(t, rep88Later.Order)
	require.NotNil(t, rep88Later.Order.Seq)
	require.EqualValues(t, 8, *rep88Later.Order.Seq)
	require.Equal(t, settlement.DeliveryDiagBlockedBehindHead, rep88Later.Order.Status)
	require.True(t, rep88Later.Order.Blocked)
	require.True(t, rep88Later.Order.BlockedByHead)
	require.NotNil(t, rep88Later.Order.HeadSeq)
	require.EqualValues(t, 0, *rep88Later.Order.HeadSeq)
	require.Contains(t, raw88Later, `"seq":0`)
	require.Contains(t, raw88Later, `"head_seq":0`)

	rep88Same, raw88Same, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":88,"store":"GooglePlay","transaction":"tx-uid88-seq0"}`)
	require.NoError(t, err, raw88Same)
	require.Equal(t, settlement.DeliveryDiagCorruptRow, rep88Same.Order.Status)
	require.True(t, rep88Same.Order.Blocked)
	require.False(t, rep88Same.Order.BlockedByHead)
	require.Nil(t, rep88Same.Order.HeadSeq)

	rep88Done, raw88Done, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":88,"store":"AppleAppStore","transaction":"tx-uid88-done"}`)
	require.NoError(t, err, raw88Done)
	require.Equal(t, settlement.DeliveryDiagDelivered, rep88Done.Order.Status)
	require.True(t, rep88Done.Order.ProofValid)
	require.False(t, rep88Done.Order.BlockedByHead)
	require.Nil(t, rep88Done.Order.HeadSeq)

	// Negative seq head (-2) also blocks seq=8 and reports head_seq=-2.
	_, err = adminDB.ExecContext(ctx, `UPDATE payment_deliveries SET seq=-2 WHERE scope=$1 AND store='GooglePlay' AND trans_id='tx-uid88-seq0'`, scope)
	require.NoError(t, err)
	rep88Neg, raw88Neg, err := invokeDeliveryStatusCLI(t, cfgDir, catalogDir, `{"uid":88,"store":"GooglePlay","transaction":"tx-uid88-seq8"}`)
	require.NoError(t, err, raw88Neg)
	require.Equal(t, settlement.DeliveryDiagBlockedBehindHead, rep88Neg.Order.Status)
	require.True(t, rep88Neg.Order.Blocked)
	require.True(t, rep88Neg.Order.BlockedByHead)
	require.NotNil(t, rep88Neg.Order.HeadSeq)
	require.EqualValues(t, -2, *rep88Neg.Order.HeadSeq)
	require.Contains(t, raw88Neg, `"head_seq":-2`)
}
