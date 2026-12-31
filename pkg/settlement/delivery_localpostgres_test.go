//go:build localpostgres

package settlement

import (
	"context"
	"maps"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type sqlRecorder struct {
	mu   sync.Mutex
	sqls []string
}

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.sqls = append(r.sqls, strings.TrimSpace(data.SQL))
	r.mu.Unlock()
	return ctx
}

func (r *sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *sqlRecorder) reset() {
	r.mu.Lock()
	r.sqls = nil
	r.mu.Unlock()
}

func (r *sqlRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sqls...)
}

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

// recoverAfterUnknownAck verifies the caller recovery contract after an unknown Ack outcome:
// re-read PG first; replay the exact same proof only when still pending (nil),
// require exact proof equality with no replay when already committed,
// and reject any conflicting proof with ErrConflict without mutating stored state.
func recoverAfterUnknownAck(
	t *testing.T,
	ctx context.Context,
	store DeliveryStore,
	rec *sqlRecorder,
	order Delivery,
	expected DeliveryProof,
) bool {
	t.Helper()

	rec.reset()
	got, err := store.Get(ctx, order)
	require.NoError(t, err)
	getStmts := rec.snapshot()
	require.Len(t, getStmts, 1)
	require.True(t, strings.HasPrefix(getStmts[0], "SELECT "))

	replayed := false
	if got == nil {
		rec.reset()
		require.NoError(t, store.Ack(ctx, expected))
		ackStmts := rec.snapshot()
		require.Len(t, ackStmts, 1)
		require.True(t, strings.HasPrefix(ackStmts[0], "UPDATE payment_deliveries"))

		confirmed, err := store.Get(ctx, order)
		require.NoError(t, err)
		require.NotNil(t, confirmed)
		require.Equal(t, expected, *confirmed)
		replayed = true
	} else {
		require.Equal(t, expected, *got)
	}

	conflict := expected
	conflict.Version++
	rec.reset()
	require.ErrorIs(t, store.Ack(ctx, conflict), ErrConflict)
	conflictStmts := rec.snapshot()
	require.Len(t, conflictStmts, 1)
	require.True(t, strings.HasPrefix(conflictStmts[0], "UPDATE payment_deliveries"))

	finalProof, err := store.Get(ctx, order)
	require.NoError(t, err)
	require.NotNil(t, finalProof)
	require.Equal(t, expected, *finalProof)
	return replayed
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

	// Attach a traced pool to prove Ack executes at most one single bounded UPDATE
	// (never a hidden second SELECT or context.WithoutCancel) across all paths.
	rec := &sqlRecorder{}
	cfg := db.GetPool().Config().Copy()
	cfg.ConnConfig.Tracer = rec
	tracedPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(tracedPool.Close)
	tracedStore, err := OpenDelivery(ctx, pg.NewDB(tracedPool), scope)
	require.NoError(t, err)

	var deliveredAtBefore time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT delivered_at FROM payment_deliveries WHERE trans_id='tx-race'").Scan(&deliveredAtBefore))

	// Idempotent re-ack uses a single UPDATE and preserves delivered_at unchanged.
	rec.reset()
	require.NoError(t, tracedStore.Ack(ctx, *stored))
	stmts := rec.snapshot()
	require.Len(t, stmts, 1)
	require.True(t, strings.HasPrefix(stmts[0], "UPDATE payment_deliveries"))

	var deliveredAtAfter time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT delivered_at FROM payment_deliveries WHERE trans_id='tx-race'").Scan(&deliveredAtAfter))
	require.True(t, deliveredAtBefore.Equal(deliveredAtAfter))

	// Conflicting re-ack uses a single UPDATE (no fallback SELECT) and returns ErrConflict.
	other := *stored
	other.Version++
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(ctx, other), ErrConflict)
	stmts = rec.snapshot()
	require.Len(t, stmts, 1)
	require.True(t, strings.HasPrefix(stmts[0], "UPDATE payment_deliveries"))

	// Canceled caller ctx returns context.Canceled immediately without WithoutCancel or SELECT.
	canceled, stop := context.WithCancel(ctx)
	stop()
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(canceled, *stored), context.Canceled)
	require.Empty(t, rec.snapshot())
	require.ErrorIs(t, tracedStore.Ack(canceled, other), context.Canceled)
	require.Empty(t, rec.snapshot())

	// Mid-flight unknown outcome (row locked until caller deadline expires):
	// Ack fails with context.DeadlineExceeded after the single UPDATE and issues ZERO follow-up SELECTs.
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-timeout", UID: 78,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	pendingTimeout, err := store.NextPending(ctx, 78)
	require.NoError(t, err)
	require.NotNil(t, pendingTimeout)

	lockTx, err := db.GetPool().Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = lockTx.Rollback(ctx) }()
	var lockedSeq int64
	require.NoError(t, lockTx.QueryRow(ctx, "SELECT seq FROM payment_deliveries WHERE trans_id='tx-timeout' FOR UPDATE").Scan(&lockedSeq))

	timeoutProof := DeliveryProof{Order: *pendingTimeout, Version: 1, Epoch: 1, BootID: "boot-t", ActivationID: "act-t"}
	shortCtx, shortCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer shortCancel()
	rec.reset()
	err = tracedStore.Ack(shortCtx, timeoutProof)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	stmts = rec.snapshot()
	require.Len(t, stmts, 1)
	require.True(t, strings.HasPrefix(stmts[0], "UPDATE payment_deliveries"))

	require.NoError(t, lockTx.Rollback(ctx))

	// After a client-side timeout, the server may have either aborted (pending/nil)
	// or committed the same proof. Caller recovery must distinguish both states.
	_ = recoverAfterUnknownAck(t, ctx, tracedStore, rec, *pendingTimeout, timeoutProof)

	// Deterministic branch 1 (uncommitted -> Get returns nil -> replay exact same proof -> confirmed).
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-unknown-pending", UID: 79,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	pendingUncommitted, err := store.NextPending(ctx, 79)
	require.NoError(t, err)
	require.NotNil(t, pendingUncommitted)
	uncommittedProof := DeliveryProof{Order: *pendingUncommitted, Version: 1, Epoch: 1, BootID: "boot-p", ActivationID: "act-p"}
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(canceled, uncommittedProof), context.Canceled)
	require.Empty(t, rec.snapshot())
	require.True(t, recoverAfterUnknownAck(t, ctx, tracedStore, rec, *pendingUncommitted, uncommittedProof))

	// Deterministic branch 2 (already committed same proof -> Get matches strictly -> no replay; delivered_at unchanged).
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-unknown-committed", UID: 80,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	pendingCommitted, err := store.NextPending(ctx, 80)
	require.NoError(t, err)
	require.NotNil(t, pendingCommitted)
	committedProof := DeliveryProof{Order: *pendingCommitted, Version: 2, Epoch: 1, BootID: "boot-c", ActivationID: "act-c"}
	require.NoError(t, store.Ack(ctx, committedProof))
	var committedAtBefore time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT delivered_at FROM payment_deliveries WHERE trans_id='tx-unknown-committed'").Scan(&committedAtBefore))
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(canceled, committedProof), context.Canceled)
	require.Empty(t, rec.snapshot())
	require.False(t, recoverAfterUnknownAck(t, ctx, tracedStore, rec, *pendingCommitted, committedProof))
	var committedAtAfter time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT delivered_at FROM payment_deliveries WHERE trans_id='tx-unknown-committed'").Scan(&committedAtAfter))
	require.True(t, committedAtBefore.Equal(committedAtAfter))

	// Deterministic conflict branch (already committed with a different proof -> Get detects mismatch, Ack fails ErrConflict).
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-unknown-conflict", UID: 81,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	pendingConflict, err := store.NextPending(ctx, 81)
	require.NoError(t, err)
	require.NotNil(t, pendingConflict)
	winnerProof := DeliveryProof{Order: *pendingConflict, Version: 3, Epoch: 1, BootID: "boot-w", ActivationID: "act-w"}
	loserProof := DeliveryProof{Order: *pendingConflict, Version: 4, Epoch: 2, BootID: "boot-l", ActivationID: "act-l"}
	require.NoError(t, store.Ack(ctx, winnerProof))
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(canceled, loserProof), context.Canceled)
	require.Empty(t, rec.snapshot())
	gotWinner, err := tracedStore.Get(ctx, *pendingConflict)
	require.NoError(t, err)
	require.NotNil(t, gotWinner)
	require.Equal(t, winnerProof, *gotWinner)
	require.NotEqual(t, loserProof, *gotWinner)
	rec.reset()
	require.ErrorIs(t, tracedStore.Ack(ctx, loserProof), ErrConflict)
	stmts = rec.snapshot()
	require.Len(t, stmts, 1)
	require.True(t, strings.HasPrefix(stmts[0], "UPDATE payment_deliveries"))
}

func TestDeliveryInvalidPrizeBlocksHeadWithoutSkipping(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "invalid-prize", "player_db")
	require.NoError(t, err)
	db, store := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cases := []struct {
		name     string
		uid      int64
		transID  string
		prize    map[int64]uint64
		wantJSON string
	}{
		{
			name:     "combo with zero qty",
			uid:      301,
			transID:  "tx-zero",
			prize:    map[int64]uint64{1: 1000, 2: 0},
			wantJSON: `{"1": 1000, "2": 0}`,
		},
		{
			name:     "overflow max int64",
			uid:      302,
			transID:  "tx-overflow",
			prize:    map[int64]uint64{1: uint64(math.MaxInt64) + 1},
			wantJSON: `{"1": 9223372036854775808}`,
		},
		{
			name:     "empty prize",
			uid:      303,
			transID:  "tx-empty",
			prize:    map[int64]uint64{},
			wantJSON: `{}`,
		},
		{
			name:     "non-positive item id",
			uid:      304,
			transID:  "tx-neg-id",
			prize:    map[int64]uint64{-1: 10},
			wantJSON: `{"-1": 10}`,
		},
	}

	for _, tc := range cases {
		badOrder := Delivery{
			Scope: scope, Store: "GooglePlay", TransID: tc.transID, UID: tc.uid,
			Product: 1, Cents: 99, Prize: tc.prize,
		}
		goodLater := Delivery{
			Scope: scope, Store: "GooglePlay", TransID: tc.transID + "-later", UID: tc.uid,
			Product: 2, Cents: 999, Prize: map[int64]uint64{1: 12000},
		}

		// Freezing invalid-prize verified orders succeeds without rolling back.
		enqueueOrder(t, ctx, db, badOrder)
		enqueueOrder(t, ctx, db, goodLater)

		var seq int64
		var state, storedPrize string
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT seq, state, prize::text FROM payment_deliveries WHERE scope=$1 AND trans_id=$2",
			scope, tc.transID).Scan(&seq, &state, &storedPrize), tc.name)
		require.Positive(t, seq, tc.name)
		require.Equal(t, deliveryPending, state, tc.name)
		require.JSONEq(t, tc.wantJSON, storedPrize, tc.name)

		// NextPending blocks at the invalid head order with explicit ErrInvalid and does NOT skip to goodLater.
		next, err := store.NextPending(ctx, tc.uid)
		require.ErrorIs(t, err, ErrInvalid, tc.name)
		require.Nil(t, next, tc.name)

		// Delivery.Valid, DeliveryProof.Valid, Get, and Ack all strictly reject the invalid order.
		badWithSeq := badOrder
		badWithSeq.Seq = seq
		require.False(t, badWithSeq.Valid(), tc.name)
		badProof := DeliveryProof{Order: badWithSeq, Version: 1, Epoch: 1, BootID: "b1", ActivationID: "a1"}
		require.False(t, badProof.Valid(), tc.name)

		_, err = store.Get(ctx, badWithSeq)
		require.ErrorIs(t, err, ErrInvalid, tc.name)
		require.ErrorIs(t, store.Ack(ctx, badProof), ErrInvalid, tc.name)
	}

	// Another UID's valid order is unaffected and delivered normally.
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-other-ok", UID: 400,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	otherNext, err := store.NextPending(ctx, 400)
	require.NoError(t, err)
	require.NotNil(t, otherNext)
	require.Equal(t, "tx-other-ok", otherNext.TransID)

	// Tampered prize digest is still reported as ErrConflict (distinct from frozen invalid prize ErrInvalid).
	_, err = db.ExecContext(ctx, "UPDATE payment_deliveries SET prize='{\"1\":0}'::jsonb WHERE scope=$1 AND trans_id='tx-other-ok'", scope)
	require.NoError(t, err)
	_, err = store.NextPending(ctx, 400)
	require.ErrorIs(t, err, ErrConflict)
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
	probe, ok := s.(PendingProbe)
	require.True(t, ok)
	has, err := probe.HasPending(ctx, 1)
	require.NoError(t, err)
	require.False(t, has)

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

func TestDeliveryAdminRecoveryLifecycle(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "rec", "player_db")
	require.NoError(t, err)
	db, store := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	poison := Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-rec-1", UID: 42,
		Product: 1, Cents: 99, Prize: map[int64]uint64{99999: 1},
	}
	valid := Delivery{
		Scope: scope, Store: "AppleAppStore", TransID: "tx-rec-2", UID: 42,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	}
	enqueueOrder(t, ctx, db, poison)
	enqueueOrder(t, ctx, db, valid)

	itemKnown := func(id int64) (uint64, bool) {
		if id == 1 {
			return 100000, true
		}
		return 0, false
	}

	diag, err := InspectDeliveryStatus(ctx, db, scope, DeliveryStatusQuery{UID: 42}, itemKnown)
	require.NoError(t, err)
	require.Equal(t, DeliveryDiagBlockedPrize, diag.Head.Status)
	require.Equal(t, int64(1), diag.Head.StateVersion)

	qRes, err := RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-rec-1",
		Action: RecoverActionQuarantine, ExpectedVersion: 1, Reason: BlockReasonUnknownItem,
	}, itemKnown)
	require.NoError(t, err)
	require.Equal(t, deliveryPending, qRes.PreviousState)
	require.Equal(t, deliveryQuarantined, qRes.State)
	require.Equal(t, int64(2), qRes.StateVersion)

	next, err := store.NextPending(ctx, 42)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, "tx-rec-2", next.TransID)
	proof2 := DeliveryProof{Order: *next, Version: 1, Epoch: 1, BootID: "b1", ActivationID: "a1"}
	require.NoError(t, store.Ack(ctx, proof2))

	qOrder := poison
	qOrder.Seq = qRes.Seq
	_, err = store.Get(ctx, qOrder)
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorIs(t, store.Ack(ctx, DeliveryProof{Order: qOrder, Version: 1, Epoch: 1, BootID: "b1", ActivationID: "a1"}), ErrConflict)

	_, err = RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "AppleAppStore", TransID: "tx-rec-2",
		Action: RecoverActionQuarantine, ExpectedVersion: 1, Reason: BlockReasonCapacity,
	}, itemKnown)
	require.ErrorIs(t, err, ErrConflict)

	_, err = RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-rec-1",
		Action: RecoverActionRelease, ExpectedVersion: 1,
	}, itemKnown)
	require.ErrorIs(t, err, ErrConflict)

	_, err = RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-rec-1",
		Action: RecoverActionRelease, ExpectedVersion: 2,
	}, nil)
	require.ErrorIs(t, err, ErrConflict)
	_, err = RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-rec-1",
		Action: RecoverActionRelease, ExpectedVersion: 2,
	}, itemKnown)
	require.ErrorIs(t, err, ErrConflict)

	fixedCatalog := func(id int64) (uint64, bool) {
		if id == 1 || id == 99999 {
			return 100000, true
		}
		return 0, false
	}
	relRes, err := RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-rec-1",
		Action: RecoverActionRelease, ExpectedVersion: 2, ScheduleWakeup: true,
	}, fixedCatalog)
	require.NoError(t, err)
	require.Equal(t, deliveryQuarantined, relRes.PreviousState)
	require.Equal(t, deliveryPending, relRes.State)
	require.Equal(t, int64(3), relRes.StateVersion)
	require.True(t, relRes.WakeupScheduled)

	var wakeups int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM player_timers WHERE scope=$1 AND sid=1 AND uid=42 AND kind='payment_delivery_wakeup' AND task_key='GooglePlay:tx-rec-1:v3'`, scope).Scan(&wakeups))
	require.Equal(t, 1, wakeups)

	_, err = RecoverDelivery(ctx, db, scope, DeliveryRecoverRequest{
		UID: 42, Store: "GooglePlay", TransID: "tx-never-existed",
		Action: RecoverActionQuarantine, ExpectedVersion: 1, Reason: BlockReasonCorruptRow,
	}, fixedCatalog)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestDeliveryHasPendingSingleQueryIndexAndScopeGuards(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "probe", "player_db")
	require.NoError(t, err)
	otherScope, err := DeliveryScope("prod", "probe-other", "player_db")
	require.NoError(t, err)
	db, _ := setupDeliveryDB(t, scope)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	rec := &sqlRecorder{}
	cfg := db.GetPool().Config().Copy()
	cfg.ConnConfig.Tracer = rec
	tracedPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(tracedPool.Close)

	store, err := OpenDelivery(ctx, pg.NewDB(tracedPool), scope)
	require.NoError(t, err)
	probe, ok := store.(PendingProbe)
	require.True(t, ok)

	// Invalid UID fails fast without touching PG.
	rec.reset()
	has, err := probe.HasPending(ctx, 0)
	require.ErrorIs(t, err, ErrInvalid)
	require.False(t, has)
	require.Empty(t, rec.snapshot())

	// Empty queue executes exactly one SELECT sc.scope, EXISTS(...) query and returns false.
	rec.reset()
	has, err = probe.HasPending(ctx, 100)
	require.NoError(t, err)
	require.False(t, has)
	stmts := rec.snapshot()
	require.Len(t, stmts, 1)
	require.True(t, strings.HasPrefix(stmts[0], "SELECT sc.scope, EXISTS("))
	require.Contains(t, stmts[0], "FROM settlement_scope sc")
	require.Contains(t, stmts[0], "WHERE sc.singleton")

	// Enqueue pending rows for UID 100 and UID 200; verify UID isolation and state transition.
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-p1", UID: 100,
		Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	})
	enqueueOrder(t, ctx, db, Delivery{
		Scope: scope, Store: "GooglePlay", TransID: "tx-p2", UID: 200,
		Product: 2, Cents: 999, Prize: map[int64]uint64{1: 12000},
	})

	rec.reset()
	has, err = probe.HasPending(ctx, 100)
	require.NoError(t, err)
	require.True(t, has)
	require.Len(t, rec.snapshot(), 1)

	has, err = probe.HasPending(ctx, 200)
	require.NoError(t, err)
	require.True(t, has)

	has, err = probe.HasPending(ctx, 300)
	require.NoError(t, err)
	require.False(t, has)

	// Confirm the query plan reuses payment_deliveries_pending(scope,uid,seq) WHERE state='pending'.
	var planLines []string
	err = pgx.BeginFunc(ctx, db.GetPool(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `EXPLAIN SELECT sc.scope, EXISTS(
 SELECT 1
 FROM payment_deliveries
 WHERE scope=$1 AND uid=$2 AND state='pending'
)
FROM settlement_scope sc
WHERE sc.singleton`, scope, int64(100))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			planLines = append(planLines, line)
		}
		return rows.Err()
	})
	require.NoError(t, err)
	require.Contains(t, strings.Join(planLines, "\n"), "payment_deliveries_pending")

	// Delivering UID 100's order flips UID 100 back to false while UID 200 stays true.
	next100, err := store.NextPending(ctx, 100)
	require.NoError(t, err)
	require.NotNil(t, next100)
	require.NoError(t, store.Ack(ctx, DeliveryProof{
		Order: *next100, Version: 2, Epoch: 1, BootID: "b1", ActivationID: "a1",
	}))

	has, err = probe.HasPending(ctx, 100)
	require.NoError(t, err)
	require.False(t, has)
	has, err = probe.HasPending(ctx, 200)
	require.NoError(t, err)
	require.True(t, has)

	// Canceled context propagates context.Canceled.
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	has, err = probe.HasPending(canceledCtx, 200)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, has)

	// Scope mismatch fails closed with ErrConflict regardless of whether pending rows exist.
	_, err = db.ExecContext(ctx, "UPDATE settlement_scope SET scope=$1 WHERE singleton", otherScope)
	require.NoError(t, err)
	for _, uid := range []int64{100, 200} {
		has, err = probe.HasPending(ctx, uid)
		require.ErrorIs(t, err, ErrConflict)
		require.False(t, has)
	}

	// New-scope store does not observe old scope's pending row.
	otherStore, err := OpenDelivery(ctx, db, otherScope)
	require.NoError(t, err)
	otherProbe, ok := otherStore.(PendingProbe)
	require.True(t, ok)
	has, err = otherProbe.HasPending(ctx, 200)
	require.NoError(t, err)
	require.False(t, has)

	// Missing settlement_scope singleton fails closed with ErrConflict.
	_, err = db.ExecContext(ctx, "DELETE FROM settlement_scope")
	require.NoError(t, err)
	for _, p := range []PendingProbe{probe, otherProbe} {
		has, err = p.HasPending(ctx, 200)
		require.ErrorIs(t, err, ErrConflict)
		require.False(t, has)
	}
}
