//go:build localpostgres

package main

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Start an isolated local PostgreSQL on a private Unix socket (no TCP).
func localSettleDB(t *testing.T) *pg.DB {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "settle-delivery-")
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
	require.Equal(t, dir, cfg.ConnConfig.Host)
	cfg.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pg.NewDB(pool)
}

func verifiedOrder(store pkg.Store, transID string, uid, product, cents int64, prize map[int64]uint64) domain.Order {
	return domain.Order{
		Store:   store,
		TransID: transID,
		UID:     uid,
		Info: domain.OrderInfo{
			Purchase: domain.Purchase{
				App:         "game",
				ProductID:   "sku",
				Token:       "verified-token",
				PurchasedMS: 1000,
			},
			Entitlement: domain.Entitlement{
				ProductID: product,
				Cents:     cents,
				Prize:     prize,
			},
		},
	}
}

func TestSettlePaymentDeliveryFlagOffAndNoBackfill(t *testing.T) {
	t.Parallel()

	db := localSettleDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	scope, err := settlement.DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	require.NoError(t, pkg.EnsureOrders(db))
	require.NoError(t, settlement.Init(ctx, db, scope))

	payOff := payments{db: db, scope: scope, deliver: false}
	_, err = payOff.change(ctx, intent{orderKey{UID: 42, Store: "GooglePlay", Transaction: "old-tx"}, 1}, false)
	require.NoError(t, err)
	require.NoError(t, payOff.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreGoogle, "old-tx", 42, 1, 99, map[int64]uint64{1: 1000})))

	// Re-running Init after old orders exist must not backfill payment_deliveries.
	require.NoError(t, settlement.Init(ctx, db, scope))

	store, err := settlement.OpenDelivery(ctx, db, scope)
	require.NoError(t, err)
	next, err := store.NextPending(ctx, 42)
	require.NoError(t, err)
	require.Nil(t, next)

	var orderCount, outboxCount, deliveryCount, timerCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM orders),
 (SELECT count(*) FROM settlement_outbox),
 (SELECT count(*) FROM payment_deliveries),
 (SELECT count(*) FROM player_timers)`).Scan(&orderCount, &outboxCount, &deliveryCount, &timerCount))
	require.Equal(t, []int{1, 1, 0, 0}, []int{orderCount, outboxCount, deliveryCount, timerCount})
}

func TestSettlePaymentDeliverySameTxCommitRollbackAndScope(t *testing.T) {
	t.Parallel()

	db := localSettleDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	scope, err := settlement.DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	require.NoError(t, pkg.EnsureOrders(db))
	require.NoError(t, settlement.Init(ctx, db, scope))

	// 1. Scope mismatch must roll back the entire settle transaction.
	wrongScopePay := payments{db: db, scope: "wrong/scope/value", deliver: true}
	_, err = wrongScopePay.change(ctx, intent{orderKey{UID: 42, Store: "GooglePlay", Transaction: "tx-scope"}, 1}, false)
	require.NoError(t, err)
	require.ErrorIs(t, wrongScopePay.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreGoogle, "tx-scope", 42, 1, 99, map[int64]uint64{1: 1000})), settlement.ErrConflict)

	var state string
	var orderCount, outboxCount, deliveryCount, timerCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
 (SELECT state FROM payment_intents WHERE trans_id='tx-scope'),
 (SELECT count(*) FROM orders),
 (SELECT count(*) FROM settlement_outbox),
 (SELECT count(*) FROM payment_deliveries),
 (SELECT count(*) FROM player_timers)`).Scan(&state, &orderCount, &outboxCount, &deliveryCount, &timerCount))
	require.Equal(t, settlement.Pending, state)
	require.Equal(t, []int{0, 0, 0, 0}, []int{orderCount, outboxCount, deliveryCount, timerCount})

	// 2. Delivery table constraint failure must roll back payment_intents, orders, settlement_outbox, and player_timers atomically.
	_, err = db.ExecContext(ctx, "ALTER TABLE payment_deliveries ADD CONSTRAINT fail_enqueue CHECK (trans_id <> 'tx-scope')")
	require.NoError(t, err)

	payOn := payments{db: db, scope: scope, deliver: true}
	require.Error(t, payOn.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreGoogle, "tx-scope", 42, 1, 99, map[int64]uint64{1: 1000})))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
 (SELECT state FROM payment_intents WHERE trans_id='tx-scope'),
 (SELECT count(*) FROM orders),
 (SELECT count(*) FROM settlement_outbox),
 (SELECT count(*) FROM payment_deliveries),
 (SELECT count(*) FROM player_timers)`).Scan(&state, &orderCount, &outboxCount, &deliveryCount, &timerCount))
	require.Equal(t, settlement.Pending, state)
	require.Equal(t, []int{0, 0, 0, 0}, []int{orderCount, outboxCount, deliveryCount, timerCount})

	_, err = db.ExecContext(ctx, "ALTER TABLE payment_deliveries DROP CONSTRAINT fail_enqueue")
	require.NoError(t, err)

	// 3. Settle all 3 bundled product tiers in order; replay is idempotent and leaves outbox.delivered untouched.
	tiers := []struct {
		store   pkg.Store
		transID string
		uid     int64
		product int64
		cents   int64
		prize   map[int64]uint64
	}{
		{pkg.StoreGoogle, "tx-scope", 42, 1, 99, map[int64]uint64{1: 1000}},
		{pkg.StoreApple, "tx-tier2", 42, 2, 999, map[int64]uint64{1: 12000}},
		{pkg.StoreGoogle, "tx-tier3", 42, 3, 1999, map[int64]uint64{1: 28000}},
		{pkg.StoreApple, "tx-other-uid", 99, 1, 99, map[int64]uint64{1: 1000}},
	}

	for _, tier := range tiers {
		_, err = payOn.change(ctx, intent{orderKey{UID: tier.uid, Store: string(tier.store), Transaction: tier.transID}, tier.product}, false)
		require.NoError(t, err)
		ord := verifiedOrder(tier.store, tier.transID, tier.uid, tier.product, tier.cents, tier.prize)
		require.NoError(t, payOn.InsertIfAbsent(ctx, ord))
		// Duplicate settle replay does not duplicate delivery row.
		require.NoError(t, payOn.InsertIfAbsent(ctx, ord))
	}

	// Cancelled order produces no delivery row.
	_, err = payOn.change(ctx, intent{orderKey{UID: 42, Store: "GooglePlay", Transaction: "tx-cancel"}, 1}, false)
	require.NoError(t, err)
	_, err = payOn.change(ctx, intent{orderKey{UID: 42, Store: "GooglePlay", Transaction: "tx-cancel"}, 1}, true)
	require.NoError(t, err)
	require.ErrorIs(t, payOn.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreGoogle, "tx-cancel", 42, 1, 99, map[int64]uint64{1: 1000})), settlement.ErrCancelled)

	store, err := settlement.OpenDelivery(ctx, db, scope)
	require.NoError(t, err)

	var prevSeq int64
	for i, tier := range tiers[:3] {
		next, err := store.NextPending(ctx, 42)
		require.NoError(t, err)
		require.NotNil(t, next)
		require.Greater(t, next.Seq, prevSeq)
		prevSeq = next.Seq
		require.Equal(t, scope, next.Scope)
		require.Equal(t, string(tier.store), next.Store)
		require.Equal(t, tier.transID, next.TransID)
		require.Equal(t, int64(42), next.UID)
		require.Equal(t, tier.product, next.Product)
		require.Equal(t, tier.cents, next.Cents)
		require.Equal(t, tier.prize, next.Prize)

		proof := settlement.DeliveryProof{
			Order:        *next,
			Version:      int64(10 + i),
			Epoch:        1,
			BootID:       "boot-settle",
			ActivationID: "act-settle",
		}
		require.NoError(t, store.Ack(ctx, proof))
	}

	none, err := store.NextPending(ctx, 42)
	require.NoError(t, err)
	require.Nil(t, none)

	// Other UID order remains pending and isolated.
	otherNext, err := store.NextPending(ctx, 99)
	require.NoError(t, err)
	require.NotNil(t, otherNext)
	require.Equal(t, "tx-other-uid", otherNext.TransID)

	// Confirm settlement_outbox.delivered remains false (independent of delivery queue).
	var outboxDelivered int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM settlement_outbox WHERE delivered").Scan(&outboxDelivered))
	require.Zero(t, outboxDelivered)
}

func TestSettleInvalidPrizeFreezesAndCommitsWithoutRollback(t *testing.T) {
	t.Parallel()

	db := localSettleDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	scope, err := settlement.DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	require.NoError(t, pkg.EnsureOrders(db))
	require.NoError(t, settlement.Init(ctx, db, scope))

	payOn := payments{db: db, scope: scope, deliver: true}

	cases := []struct {
		name     string
		uid      int64
		transID  string
		prize    map[int64]uint64
		wantJSON string
	}{
		{
			name:     "combo with zero qty",
			uid:      501,
			transID:  "tx-bad-zero",
			prize:    map[int64]uint64{1: 1000, 2: 0},
			wantJSON: `{"1":1000,"2":0}`,
		},
		{
			name:     "overflow max int64",
			uid:      502,
			transID:  "tx-bad-overflow",
			prize:    map[int64]uint64{1: uint64(math.MaxInt64) + 1},
			wantJSON: `{"1":9223372036854775808}`,
		},
		{
			name:     "empty prize",
			uid:      503,
			transID:  "tx-bad-empty",
			prize:    map[int64]uint64{},
			wantJSON: `{}`,
		},
	}

	store, err := settlement.OpenDelivery(ctx, db, scope)
	require.NoError(t, err)

	for _, tc := range cases {
		_, err = payOn.change(ctx, intent{orderKey{UID: tc.uid, Store: "GooglePlay", Transaction: tc.transID}, 1}, false)
		require.NoError(t, err, tc.name)
		ord := verifiedOrder(pkg.StoreGoogle, tc.transID, tc.uid, 1, 99, tc.prize)
		require.NoError(t, payOn.InsertIfAbsent(ctx, ord), tc.name)
		// Replay stays idempotent.
		require.NoError(t, payOn.InsertIfAbsent(ctx, ord), tc.name)

		var intentState, deliveryState, storedPrize string
		var orderCount, outboxCount, deliveryCount int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT
 (SELECT state FROM payment_intents WHERE trans_id=$1),
 (SELECT count(*) FROM orders WHERE trans_id=$1),
 (SELECT count(*) FROM settlement_outbox WHERE business_id=$1),
 (SELECT count(*) FROM payment_deliveries WHERE trans_id=$1),
 (SELECT state FROM payment_deliveries WHERE trans_id=$1),
 (SELECT prize::text FROM payment_deliveries WHERE trans_id=$1)`, tc.transID).Scan(
			&intentState, &orderCount, &outboxCount, &deliveryCount, &deliveryState, &storedPrize,
		), tc.name)
		require.Equal(t, settlement.Settled, intentState, tc.name)
		require.Equal(t, []int{1, 1, 1}, []int{orderCount, outboxCount, deliveryCount}, tc.name)
		var wakeupCount int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM player_timers WHERE scope=$1 AND sid=1 AND uid=$2 AND kind='payment_delivery_wakeup' AND task_key=$3`, scope, tc.uid, "GooglePlay:"+tc.transID).Scan(&wakeupCount), tc.name)
		require.Equal(t, 1, wakeupCount, tc.name)
		require.Equal(t, "pending", deliveryState, tc.name)
		require.JSONEq(t, tc.wantJSON, storedPrize, tc.name)

		// Settle a later valid order for the same UID; delivery must remain blocked on the invalid head order.
		laterID := tc.transID + "-valid"
		_, err = payOn.change(ctx, intent{orderKey{UID: tc.uid, Store: "GooglePlay", Transaction: laterID}, 2}, false)
		require.NoError(t, err, tc.name)
		require.NoError(t, payOn.InsertIfAbsent(ctx, verifiedOrder(pkg.StoreGoogle, laterID, tc.uid, 2, 999, map[int64]uint64{1: 12000})), tc.name)

		next, err := store.NextPending(ctx, tc.uid)
		require.ErrorIs(t, err, settlement.ErrInvalid, tc.name)
		require.Nil(t, next, tc.name)
	}
}

//nolint:paralleltest // Exercises process-level PANTHEON_PAYMENT_DELIVERY lookup via execute.
func TestSettleExecuteInitAndInvalidDeliveryEnv(t *testing.T) {
	prev, had := os.LookupEnv(settlement.DeliveryEnv)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(settlement.DeliveryEnv, prev)
		} else {
			_ = os.Unsetenv(settlement.DeliveryEnv)
		}
	})

	db := localSettleDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	bc := &conf.Bootstrap{
		Label: &conf.Label{Profile: "prod", Color: "blue"},
		Data:  &conf.Data{Mongo: &conf.Data_Mongo{Database: "player"}},
	}

	t.Setenv(settlement.DeliveryEnv, "invalid")
	_, err := execute(ctx, db, bc, "", "init", struct{}{})
	require.ErrorIs(t, err, settlement.ErrInvalid)

	t.Setenv(settlement.DeliveryEnv, "0")
	res, err := execute(ctx, db, bc, "", "init", struct{}{})
	require.NoError(t, err)
	require.Equal(t, "ready", res)

	scope, err := settlement.DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	store, err := settlement.OpenDelivery(ctx, db, scope)
	require.NoError(t, err)
	require.Equal(t, scope, store.Scope())
}
