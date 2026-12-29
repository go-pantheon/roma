//go:build localpostgres

package settlement

import (
	"context"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func setupDeliveryDB(t *testing.T, scope string) (*pg.DB, DeliveryStore) {
	t.Helper()
	db := projectionDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	_, err := db.ExecContext(ctx, "CREATE TABLE orders(store text, trans_id text)")
	require.NoError(t, err)
	require.NoError(t, Init(ctx, db, scope))

	store, err := OpenDelivery(ctx, db, scope)
	require.NoError(t, err)
	require.Equal(t, scope, store.Scope())
	return db, store
}

func enqueueOrder(t *testing.T, ctx context.Context, db *pg.DB, d Delivery) {
	t.Helper()
	err := pgx.BeginFunc(ctx, db.GetPool(), func(tx pgx.Tx) error {
		return EnqueueDeliveryTx(ctx, tx, d)
	})
	require.NoError(t, err)
}

func TestDeliveryStoreLifecycleAndOrdering(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "blue", "player_db")
	require.NoError(t, err)
	db, store := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	_, err = OpenDelivery(ctx, db, "wrong-scope")
	require.ErrorIs(t, err, ErrConflict)

	// Empty queue returns (nil, nil).
	got, err := store.NextPending(ctx, 100)
	require.NoError(t, err)
	require.Nil(t, got)
	_, err = store.NextPending(ctx, 0)
	require.ErrorIs(t, err, ErrInvalid)

	order1 := Delivery{Scope: scope, Store: "GooglePlay", TransID: "tx-1", UID: 100, Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000}}
	order2 := Delivery{Scope: scope, Store: "AppleAppStore", TransID: "tx-2", UID: 100, Product: 2, Cents: 999, Prize: map[int64]uint64{1: 12000}}
	order3 := Delivery{Scope: scope, Store: "GooglePlay", TransID: "tx-3", UID: 200, Product: 3, Cents: 1999, Prize: map[int64]uint64{1: 28000}}

	enqueueOrder(t, ctx, db, order1)
	enqueueOrder(t, ctx, db, order2)
	enqueueOrder(t, ctx, db, order3)

	// NextPending returns orders strictly by (uid, seq).
	next1, err := store.NextPending(ctx, 100)
	require.NoError(t, err)
	require.NotNil(t, next1)
	require.Equal(t, "tx-1", next1.TransID)
	require.Positive(t, next1.Seq)
	require.Equal(t, order1.Prize, next1.Prize)

	// Pending order Get returns (nil, nil).
	proof, err := store.Get(ctx, *next1)
	require.NoError(t, err)
	require.Nil(t, proof)

	// Missing order returns ErrNotFound; mismatched fields return ErrConflict.
	missing := *next1
	missing.TransID = "tx-missing"
	_, err = store.Get(ctx, missing)
	require.ErrorIs(t, err, ErrNotFound)

	for name, mutate := range map[string]func(*Delivery){
		"scope":   func(v *Delivery) { v.Scope = "other" },
		"uid":     func(v *Delivery) { v.UID++ },
		"seq":     func(v *Delivery) { v.Seq++ },
		"product": func(v *Delivery) { v.Product++ },
		"cents":   func(v *Delivery) { v.Cents++ },
		"prize":   func(v *Delivery) { v.Prize = map[int64]uint64{1: 999} },
	} {
		bad := *next1
		bad.Prize = maps.Clone(next1.Prize)
		mutate(&bad)
		_, err = store.Get(ctx, bad)
		require.ErrorIs(t, err, ErrConflict, name)
		err = store.Ack(ctx, DeliveryProof{Order: bad, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1"})
		require.ErrorIs(t, err, ErrConflict, name)
	}

	// Valid Ack records immutable proof.
	p1 := DeliveryProof{Order: *next1, Version: 2, Epoch: 1, BootID: "boot-1", ActivationID: "act-1"}
	require.NoError(t, store.Ack(ctx, p1))

	// Get returns exact proof; identical Ack is idempotent.
	stored, err := store.Get(ctx, *next1)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, p1, *stored)
	require.NoError(t, store.Ack(ctx, p1))

	// Different proof on already delivered order is rejected without mutating stored proof.
	for name, mutate := range map[string]func(*DeliveryProof){
		"version":    func(v *DeliveryProof) { v.Version++ },
		"epoch":      func(v *DeliveryProof) { v.Epoch++ },
		"boot":       func(v *DeliveryProof) { v.BootID = "boot-2" },
		"activation": func(v *DeliveryProof) { v.ActivationID = "act-2" },
	} {
		conflict := p1
		mutate(&conflict)
		require.ErrorIs(t, store.Ack(ctx, conflict), ErrConflict, name)
	}
	storedAfter, err := store.Get(ctx, *next1)
	require.NoError(t, err)
	require.Equal(t, p1, *storedAfter)

	// NextPending advances to seq 2 for UID 100 and remains isolated for UID 200.
	next2, err := store.NextPending(ctx, 100)
	require.NoError(t, err)
	require.NotNil(t, next2)
	require.Equal(t, "tx-2", next2.TransID)
	require.Greater(t, next2.Seq, next1.Seq)

	next3, err := store.NextPending(ctx, 200)
	require.NoError(t, err)
	require.NotNil(t, next3)
	require.Equal(t, "tx-3", next3.TransID)
	require.Greater(t, next3.Seq, next2.Seq)
}

func TestDeliveryAckUnknownReplyAndConcurrency(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "green", "player_db")
	require.NoError(t, err)
	db, store := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-race", UID: 77,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	pending, err := store.NextPending(ctx, 77)
	require.NoError(t, err)
	require.NotNil(t, pending)

	proofA := DeliveryProof{Order: *pending, Version: 5, Epoch: 3, BootID: "old-boot", ActivationID: "old-act"}
	proofB := DeliveryProof{Order: *pending, Version: 6, Epoch: 4, BootID: "new-boot", ActivationID: "new-act"}

	// Concurrent ack race between two proofs: exactly one proof persists,
	// identical retries succeed, and the other proof gets ErrConflict.
	var wg sync.WaitGroup
	errsA := make([]error, 6)
	errsB := make([]error, 6)
	start := make(chan struct{})
	for i := range errsA {
		wg.Go(func() {
			<-start
			errsA[i] = store.Ack(ctx, proofA)
		})
		wg.Go(func() {
			<-start
			errsB[i] = store.Ack(ctx, proofB)
		})
	}
	close(start)
	wg.Wait()

	stored, err := store.Get(ctx, *pending)
	require.NoError(t, err)
	require.NotNil(t, stored)
	if reflect.DeepEqual(*stored, proofA) {
		for _, e := range errsA {
			require.NoError(t, e)
		}
		for _, e := range errsB {
			require.ErrorIs(t, e, ErrConflict)
		}
	} else {
		require.Equal(t, proofB, *stored)
		for _, e := range errsB {
			require.NoError(t, e)
		}
		for _, e := range errsA {
			require.ErrorIs(t, e, ErrConflict)
		}
	}

	// Simulate unknown write outcome (canceled caller ctx) after commit:
	// Ack re-reads PG and confirms identical proof idempotently, while rejecting conflict.
	canceled, stop := context.WithCancel(ctx)
	stop()
	require.NoError(t, store.Ack(canceled, *stored))

	other := *stored
	other.Version++
	require.ErrorIs(t, store.Ack(canceled, other), ErrConflict)
}

func TestOpenDeliverySchemaAndPrivilegeChecks(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "red", "player_db")
	require.NoError(t, err)
	db := projectionDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Uninitialized DB fails OpenDelivery.
	_, err = OpenDelivery(ctx, db, scope)
	require.Error(t, err)

	_, err = db.ExecContext(ctx, "CREATE TABLE orders(store text, trans_id text)")
	require.NoError(t, err)
	require.NoError(t, Init(ctx, db, scope))

	// Create restricted role with only SELECT on settlement_scope and SELECT+UPDATE on payment_deliveries.
	for _, stmt := range []string{
		"CREATE ROLE delivery_reader LOGIN",
		"CREATE ROLE delivery_ro LOGIN",
		"REVOKE ALL ON ALL TABLES IN SCHEMA public FROM PUBLIC",
		"GRANT USAGE ON SCHEMA public TO delivery_reader, delivery_ro",
		"GRANT SELECT ON settlement_scope TO delivery_reader, delivery_ro",
		"GRANT SELECT, UPDATE ON payment_deliveries TO delivery_reader",
		"GRANT SELECT ON payment_deliveries TO delivery_ro",
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	connectAs := func(user string) *pg.DB {
		t.Helper()
		cfg := db.GetPool().Config().Copy()
		cfg.ConnConfig.User = user
		pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		return pg.NewDB(pool)
	}

	// Least-privilege runtime role succeeds without INSERT/DELETE/CREATE.
	okDB := connectAs("delivery_reader")
	s, err := OpenDelivery(ctx, okDB, scope)
	require.NoError(t, err)
	require.Equal(t, scope, s.Scope())

	// Read-only role without UPDATE is rejected.
	roDB := connectAs("delivery_ro")
	_, err = OpenDelivery(ctx, roDB, scope)
	require.Error(t, err)

	// Corrupted schema (missing column) is rejected.
	_, err = db.ExecContext(ctx, "ALTER TABLE payment_deliveries DROP COLUMN proof_activation_id")
	require.NoError(t, err)
	_, err = OpenDelivery(ctx, db, scope)
	require.Error(t, err)
}

func TestEnqueueDeliveryScopeMismatchRollsBack(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "gold", "player_db")
	require.NoError(t, err)
	db, store := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	err = pgx.BeginFunc(ctx, db.GetPool(), func(tx pgx.Tx) error {
		return EnqueueDeliveryTx(ctx, tx, Delivery{
			Scope: "wrong-scope", Store: "GooglePlay", TransID: "tx-bad", UID: 55,
			Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
		})
	})
	require.ErrorIs(t, err, ErrConflict)

	got, err := store.NextPending(ctx, 55)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestDeliveryDeliveredCheckRejectsNullProofColumns(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "check", "player_db")
	require.NoError(t, err)
	db, _ := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-chk", UID: 88,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})

	badUpdates := map[string]string{
		"null proof_version":       `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=NULL, proof_epoch=1, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"null proof_epoch":         `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=1, proof_epoch=NULL, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"both null version epoch":  `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=NULL, proof_epoch=NULL, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"zero proof_version":       `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=0, proof_epoch=1, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"zero proof_epoch":         `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=1, proof_epoch=0, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"null delivered_at":        `UPDATE payment_deliveries SET state='delivered', delivered_at=NULL, proof_version=1, proof_epoch=1, proof_boot_id='b1', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"empty proof_boot_id":      `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=1, proof_epoch=1, proof_boot_id='', proof_activation_id='a1' WHERE trans_id='tx-chk'`,
		"empty proof_activation":   `UPDATE payment_deliveries SET state='delivered', delivered_at=now(), proof_version=1, proof_epoch=1, proof_boot_id='b1', proof_activation_id='' WHERE trans_id='tx-chk'`,
		"pending with proof field": `UPDATE payment_deliveries SET proof_version=1 WHERE trans_id='tx-chk'`,
	}

	for name, sqlStmt := range badUpdates {
		_, err = db.ExecContext(ctx, sqlStmt)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, name)
		require.Equal(t, "23514", pgErr.Code, name)
	}

	var state string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM payment_deliveries WHERE trans_id='tx-chk'").Scan(&state))
	require.Equal(t, deliveryPending, state)
}

func TestDeliveryBlocksStaleQueueAfterScopeChange(t *testing.T) {
	t.Parallel()

	oldScope, err := DeliveryScope("prod", "old", "player_db")
	require.NoError(t, err)
	newScope, err := DeliveryScope("prod", "new", "player_db")
	require.NoError(t, err)

	db, oldStore := setupDeliveryDB(t, oldScope)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	enqueueOrder(t, ctx, db, Delivery{
		Scope: oldScope, Store: "GooglePlay", TransID: "tx-old-scope", UID: 66,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	oldOrder, err := oldStore.NextPending(ctx, 66)
	require.NoError(t, err)
	require.NotNil(t, oldOrder)

	// Simulate preset settlement_scope changing to a new scope.
	_, err = db.ExecContext(ctx, "UPDATE settlement_scope SET scope=$1 WHERE singleton", newScope)
	require.NoError(t, err)

	// Existing store bound to oldScope must fail closed on NextPending, Get, and Ack.
	_, err = oldStore.NextPending(ctx, 66)
	require.ErrorIs(t, err, ErrConflict)
	_, err = oldStore.Get(ctx, *oldOrder)
	require.ErrorIs(t, err, ErrConflict)
	err = oldStore.Ack(ctx, DeliveryProof{
		Order: *oldOrder, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1",
	})
	require.ErrorIs(t, err, ErrConflict)

	// Reopening under oldScope is rejected.
	_, err = OpenDelivery(ctx, db, oldScope)
	require.ErrorIs(t, err, ErrConflict)

	// New store bound to newScope never sees or delivers oldScope's stale queue.
	newStore, err := OpenDelivery(ctx, db, newScope)
	require.NoError(t, err)
	got, err := newStore.NextPending(ctx, 66)
	require.NoError(t, err)
	require.Nil(t, got)
	_, err = newStore.Get(ctx, *oldOrder)
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorIs(t, newStore.Ack(ctx, DeliveryProof{
		Order: *oldOrder, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1",
	}), ErrConflict)

	// New-scope order works cleanly while old-scope row remains untouched pending.
	enqueueOrder(t, ctx, db, Delivery{
		Scope: newScope, Store: "GooglePlay", TransID: "tx-new-scope", UID: 66,
		Product: 2, Cents: 999, Prize: map[int64]uint64{1: 12000},
	})
	newOrder, err := newStore.NextPending(ctx, 66)
	require.NoError(t, err)
	require.NotNil(t, newOrder)
	require.Equal(t, "tx-new-scope", newOrder.TransID)
	require.NoError(t, newStore.Ack(ctx, DeliveryProof{
		Order: *newOrder, Version: 3, Epoch: 1, BootID: "b2", ActivationID: "a2",
	}))

	var oldState string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT state FROM payment_deliveries WHERE scope=$1 AND trans_id='tx-old-scope'", oldScope).Scan(&oldState))
	require.Equal(t, deliveryPending, oldState)
}
