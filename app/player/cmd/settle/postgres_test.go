//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/settlement/settletest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
)

type fixture struct {
	settletest.Fixture
	path string
}

func setup(t *testing.T) fixture {
	t.Helper()
	x := configFixture(t, settletest.New(t))
	x.call(t, "init", "{}", nil)
	return x
}

func configFixture(t *testing.T, f settletest.Fixture) fixture {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	yaml := fmt.Sprintf("label:\n  profile: test\n  color: blue\ndata:\n  postgresql:\n    source: %q\n    database: %s\n  mongo:\n    source: %q\n    database: %s\n", f.DSN, f.Name, f.URI, f.Name)
	require.NoError(t, root.WriteFile("config.yaml", []byte(yaml), 0600))
	return fixture{f, filepath.Join(dir, "config.yaml")}
}

func (f fixture) playerConfig(t *testing.T) fixture {
	t.Helper()
	source, ok := strings.CutPrefix(f.URI, "mongodb://")
	require.True(t, ok)
	f.URI = source
	return configFixture(t, f.Fixture)
}

func (f fixture) call(t *testing.T, op, req string, out any) {
	t.Helper()
	var buf bytes.Buffer
	if err := run(op, f.path, "", strings.NewReader(req), &buf); err != nil {
		t.Fatalf("%s: %s", op, report(err))
	}
	if out != nil {
		require.NoError(t, json.Unmarshal(buf.Bytes(), out))
	}
}

const registration = `{"match_id":7,"generation":2,"player_a":10,"player_b":42,"rule":"zero-sum-v1","epoch":3,"boot_id":"boot","activation_id":"act","version":8,"points":17}`

var resultRequest = `{"winner":10,` + registration[1:]

func TestRunMatchPostgres(t *testing.T) {
	t.Parallel()
	f := setup(t)
	req := resultRequest
	var m settlement.Match
	f.call(t, "register", registration, &m)
	require.Equal(t, settlement.Pending, m.State)
	var result settlement.Result
	f.call(t, "settle", req, &result)
	require.EqualValues(t, 7, result.MatchID)
	require.EqualValues(t, 17, result.DeltaA)
	require.EqualValues(t, -17, result.DeltaB)
	for _, bad := range []string{strings.Replace(req, "17}", "18}", 1), strings.Replace(req, "boot\"", "other\"", 1), strings.Replace(req, `"winner":10`, `"winner":42`, 1)} {
		var out bytes.Buffer
		require.ErrorIs(t, run("settle", f.path, "", strings.NewReader(bad), &out), settlement.ErrConflict)
		require.Empty(t, out.Bytes())
	}
	f.call(t, "match", `{"match_id":7}`, &m)
	require.Equal(t, &result, m.Result)
	f.call(t, "cancel", `{"match_id":7,"generation":2}`, &m)
	require.Equal(t, settlement.Settled, m.State)
}

func TestKillAfterSeal(t *testing.T) {
	t.Parallel()
	t.Run("uri", func(t *testing.T) {
		t.Parallel()
		testKillAfterSeal(t, setup(t))
	})
	t.Run("player", func(t *testing.T) {
		t.Parallel()
		testKillAfterSeal(t, setup(t).playerConfig(t))
	})
}

func testKillAfterSeal(t *testing.T, f fixture) {
	t.Helper()
	ctx := t.Context()
	dir := filepath.Dir(f.path)
	work, err := exec.CommandContext(ctx, "go", "env", "GOWORK").Output()
	require.NoError(t, err)
	build := exec.CommandContext(ctx, "go", "build", "-race", "-o", "./settle", "github.com/go-pantheon/roma/app/player/cmd/settle")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK="+strings.TrimSpace(string(work)))
	require.NoError(t, build.Run())
	var m settlement.Match
	f.call(t, "register", registration, &m)
	// A row lock permits the initial read but stops finalization after Mongo.
	tx, err := f.DB.BeginTx(ctx, pgx.TxOptions{})
	require.NoError(t, err)
	defer func() {
		if err := tx.Rollback(context.Background()); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error("rollback failed")
		}
	}()
	_, err = tx.Exec(ctx, "SELECT 1 FROM pvp_settlements WHERE match_id=7 FOR UPDATE")
	require.NoError(t, err)
	child := exec.CommandContext(ctx, "./settle", "-conf", "config.yaml", "settle")
	child.Dir = dir
	child.Stdin = strings.NewReader(resultRequest)
	require.NoError(t, child.Start())
	coll := f.Mongo.Collection("pvp_evidence", options.Collection().SetReadConcern(readconcern.Majority()))
	require.Eventually(t, func() bool {
		return coll.FindOne(ctx, bson.M{"_id": m.Key, "closed": true, "version": 9, "winner": 10}).Err() == nil
	}, 15*time.Second, 20*time.Millisecond)
	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	require.NoError(t, tx.Rollback(ctx))
	var state string
	require.NoError(t, f.DB.QueryRowContext(ctx, "SELECT state FROM pvp_settlements WHERE match_id=7").Scan(&state))
	require.Equal(t, "pending", state)
	worker := exec.CommandContext(ctx, "./settle", "-conf", "config.yaml", "worker")
	worker.Dir = dir
	worker.Stdin = strings.NewReader("{}")
	require.NoError(t, worker.Start())
	require.Eventually(t, func() bool {
		var n int
		err := f.DB.QueryRowContext(ctx, `SELECT count(*) FROM settlement_outbox WHERE delivered AND business_id=$1`, m.Key).Scan(&n)
		return err == nil && n == 2
	}, 15*time.Second, 30*time.Millisecond)
	require.NoError(t, worker.Process.Signal(os.Interrupt))
	require.NoError(t, worker.Wait())
	_, err = f.DB.ExecContext(ctx, "UPDATE settlement_outbox SET delivered=false")
	require.NoError(t, err)
	f.call(t, "recover", "{}", nil)
	var winner, scoreA, scoreB, n int
	require.NoError(t, f.DB.QueryRowContext(ctx, `SELECT state,(result->>'winner')::bigint,
 (SELECT points FROM settlement_projection WHERE uid=10),
 (SELECT points FROM settlement_projection WHERE uid=42),
 (SELECT count(*) FROM settlement_receipts) FROM pvp_settlements WHERE match_id=7`).Scan(&state, &winner, &scoreA, &scoreB, &n))
	require.Equal(t, "settled", state)
	require.Equal(t, []int{10, 17, -17, 2}, []int{winner, scoreA, scoreB, n})
}

func TestOrderProjection(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	const auth = `{"uid":42,"store":"GooglePlay","transaction":"tx","product":8}`
	const key = `{"uid":42,"store":"GooglePlay","transaction":"tx"}`
	var p payment
	f.call(t, "authorize", auth, &p)
	require.Equal(t, settlement.Pending, p.State)
	pay := payments{db: f.DB}
	order := domain.Order{Store: pkg.StoreGoogle, TransID: "tx", UID: 42, Info: domain.OrderInfo{
		Purchase:    domain.Purchase{App: "game", ProductID: "108", Token: "test", PurchasedMS: 1000},
		Entitlement: domain.Entitlement{ProductID: 8, Cents: 99, Prize: map[int64]uint64{7: 11}},
	}}
	bad := order
	bad.UID++
	require.ErrorIs(t, pay.InsertIfAbsent(ctx, bad), settlement.ErrConflict)
	bad = order
	bad.Info.Entitlement.ProductID++
	require.ErrorIs(t, pay.InsertIfAbsent(ctx, bad), settlement.ErrConflict)
	var out bytes.Buffer
	require.Error(t, run("purchase", f.path, "", strings.NewReader(strings.Replace(auth, "}", `,"receipt":"fake"}`, 1)), &out))
	require.Empty(t, out.Bytes())
	f.call(t, "order", key, &p)
	require.Equal(t, settlement.Pending, p.State)
	// Enter at the verified OrderRepo boundary. No store credentials are needed.
	require.NoError(t, pay.InsertIfAbsent(ctx, order))
	require.NoError(t, pay.InsertIfAbsent(ctx, order))
	changed := order
	changed.Info.Entitlement.Cents++
	require.ErrorIs(t, pay.InsertIfAbsent(ctx, changed), settlement.ErrConflict)
	f.call(t, "cancel-order", auth, &p)
	require.Equal(t, settlement.Settled, p.State)
	var e domain.Entitlement
	f.call(t, "entitlement", key, &e)
	require.Equal(t, order.Info.Entitlement, e)
	f.call(t, "recover", "{}", nil)
	_, err := f.DB.ExecContext(ctx, "UPDATE settlement_outbox SET delivered=false")
	require.NoError(t, err)
	f.call(t, "recover", "{}", nil)
	var cents, n, prize int
	require.NoError(t, f.DB.QueryRowContext(ctx, `SELECT cents,(SELECT count(*) FROM orders),
 (SELECT (entitlement->'prize'->>'7')::bigint FROM settlement_receipts) FROM settlement_projection WHERE uid=42`).Scan(&cents, &n, &prize))
	require.Equal(t, []int{99, 1, 11}, []int{cents, n, prize})
}

func TestOrderCancelRace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	pay := payments{db: f.DB}
	ctx := t.Context()
	for i := range 8 {
		id := fmt.Sprint(i)
		key := intent{orderKey{42, "AppleAppStore", id}, 8}
		_, err := pay.change(ctx, key, false)
		require.NoError(t, err)
		if i == 0 {
			_, err = pay.change(ctx, key, true)
			require.NoError(t, err)
		}
		order := domain.Order{Store: pkg.StoreApple, TransID: id, UID: 42, Info: domain.OrderInfo{
			Purchase:    domain.Purchase{App: "game", ProductID: "game.8", Token: "test", PurchasedMS: 1},
			Entitlement: domain.Entitlement{ProductID: 8, Cents: 99},
		}}
		var wg sync.WaitGroup
		var cancelErr error
		var got payment
		errs := make([]error, 4)
		wg.Go(func() { got, cancelErr = pay.change(ctx, key, true) })
		for j := range errs {
			wg.Go(func() { errs[j] = pay.InsertIfAbsent(ctx, order) })
		}
		wg.Wait()
		require.NoError(t, cancelErr)
		var n int
		require.NoError(t, f.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM orders WHERE trans_id=$1)+(SELECT count(*) FROM settlement_outbox WHERE business_id=$1)`, id).Scan(&n))
		if i == 0 {
			require.Equal(t, settlement.Cancelled, got.State)
		}
		if got.State == settlement.Cancelled {
			require.Zero(t, n)
			for _, err := range errs {
				require.ErrorIs(t, err, settlement.ErrCancelled)
			}
		} else {
			require.Equal(t, settlement.Settled, got.State)
			require.Equal(t, 2, n)
			for _, err := range errs {
				require.NoError(t, err)
			}
		}
	}
}

func TestPendingOrderArbitration(t *testing.T) {
	t.Parallel()
	f := setup(t)
	const auth = `{"uid":42,"store":"GooglePlay","transaction":"late","product":8}`
	const key = `{"uid":42,"store":"GooglePlay","transaction":"late"}`
	f.call(t, "authorize", auth, nil)
	_, err := f.DB.ExecContext(t.Context(), "UPDATE payment_intents SET created_at=now()-interval '25 hours'")
	require.NoError(t, err)
	f.call(t, "recover", "{}", nil)
	var p payment
	f.call(t, "order", key, &p)
	require.Equal(t, settlement.Arbitration, p.State)
	var out bytes.Buffer
	require.ErrorIs(t, run("purchase", f.path, "", strings.NewReader(strings.Replace(auth, "}", `,"receipt":"late"}`, 1)), &out), settlement.ErrArbitration)
	require.Empty(t, out.Bytes())
	var n int
	require.NoError(t, f.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM orders").Scan(&n))
	require.Zero(t, n)
}

func TestSettleDuringRevocation(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.call(t, "register", registration, nil)
	_, err := f.DB.ExecContext(t.Context(), "UPDATE pvp_settlements SET state='revoking' WHERE match_id=7")
	require.NoError(t, err)
	var out bytes.Buffer
	err = run("settle", f.path, "", strings.NewReader(resultRequest), &out)
	require.ErrorIs(t, err, settlement.ErrPending)
	require.NotErrorIs(t, err, settlement.ErrCancelled)
	require.Equal(t, "pending", report(err))
	require.Empty(t, out.Bytes())
	f.call(t, "recover", "{}", nil)
	err = run("settle", f.path, "", strings.NewReader(resultRequest), &out)
	require.ErrorIs(t, err, settlement.ErrCancelled)
	require.Equal(t, "cancelled", report(err))
	require.Empty(t, out.Bytes())
}

func TestTombstoneRequiresCancellationReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cmd string
		confirmed bool
	}{
		{"register/revoking", "insert", false},
		{"register/cancelled", "insert", true},
		{"settle/revoking", "update", false},
		{"settle/cancelled", "update", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := setup(t)
			var m settlement.Match
			f.call(t, "register", registration, &m)
			require.Equal(t, settlement.Pending, m.State)
			if !tc.confirmed {
				_, err := f.DB.ExecContext(ctx, "ALTER TABLE pvp_settlements ADD CONSTRAINT block_cancel CHECK (state <> 'cancelled')")
				require.NoError(t, err)
			}

			// Run cancellation on a separate connection after the pending read,
			// just before the retry sends its Mongo write.
			var cancelErr error
			monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
				if e.CommandName == tc.cmd {
					cancelErr = run("cancel", f.path, "", strings.NewReader(`{"match_id":7,"generation":2}`), &bytes.Buffer{})
				}
			}}
			client, err := mongo.Connect(options.Client().ApplyURI(f.URI).SetRetryWrites(false).SetMonitor(monitor))
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Disconnect(context.Background())) }()
			var scope string
			require.NoError(t, f.DB.QueryRowContext(ctx, "SELECT scope FROM settlement_scope").Scan(&scope))
			svc, err := settlement.Open(ctx, f.DB, scope, settlement.NewEvidence(client.Database(f.Name)))
			require.NoError(t, err)
			if tc.cmd == "insert" {
				_, err = svc.Register(ctx, m.Terms)
			} else {
				_, err = svc.Settle(ctx, settlement.Agreement{Terms: m.Terms, Winner: m.PlayerA})
			}
			f.call(t, "match", `{"match_id":7}`, &m)
			if tc.confirmed {
				require.NoError(t, cancelErr)
				require.Equal(t, settlement.Cancelled, m.State)
				require.ErrorIs(t, err, settlement.ErrCancelled)
				require.Equal(t, "cancelled", report(err))
				return
			}
			var failure *pgconn.PgError
			require.ErrorAs(t, cancelErr, &failure)
			require.Equal(t, "block_cancel", failure.ConstraintName)
			require.NoError(t, f.Mongo.Collection("pvp_evidence").FindOne(ctx, bson.M{"_id": m.Key, "closed": true, "revoked": true}).Err())
			require.Equal(t, settlement.Revoking, m.State)
			require.Equal(t, "pending", report(err))
			require.ErrorIs(t, err, settlement.ErrPending)
			require.NotErrorIs(t, err, settlement.ErrCancelled)

			_, err = f.DB.ExecContext(ctx, "ALTER TABLE pvp_settlements DROP CONSTRAINT block_cancel")
			require.NoError(t, err)
			f.call(t, "recover", "{}", nil)
			f.call(t, "register", registration, &m)
			require.Equal(t, settlement.Cancelled, m.State)
			err = run("settle", f.path, "", strings.NewReader(resultRequest), &bytes.Buffer{})
			require.ErrorIs(t, err, settlement.ErrCancelled)
			var count int
			require.NoError(t, f.DB.QueryRowContext(ctx, "SELECT count(*) FROM settlement_outbox").Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestPlayerMongoSource(t *testing.T) {
	t.Parallel()
	f := setup(t)
	bare := f.playerConfig(t)
	bare.call(t, "init", "{}", nil)
	f.call(t, "register", registration, nil)
	_, err := f.DB.ExecContext(t.Context(), "UPDATE pvp_settlements SET state='revoking' WHERE match_id=7")
	require.NoError(t, err)
	bare.call(t, "recover", "{}", nil)
	var m settlement.Match
	f.call(t, "match", `{"match_id":7}`, &m)
	require.Equal(t, settlement.Cancelled, m.State)
	require.NoError(t, f.Mongo.Collection("pvp_evidence").FindOne(t.Context(), bson.M{"_id": m.Key, "revoked": true}).Err())
	f.call(t, "recover", "{}", nil)
}

func TestRecoverDuringMongoOutage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := setup(t)
	f.call(t, "register", registration, nil)
	f.call(t, "settle", resultRequest, nil)
	f.call(t, "authorize", `{"uid":42,"store":"GooglePlay","transaction":"late","product":8}`, nil)
	for id := 10; id < 18; id++ {
		req := strings.Replace(registration, `"match_id":7`, fmt.Sprintf(`"match_id":%d`, id), 1)
		f.call(t, "register", req, nil)
	}
	_, err := f.DB.ExecContext(ctx, `UPDATE pvp_settlements SET state='revoking' WHERE match_id>=10;
 UPDATE payment_intents SET created_at=now()-interval '25 hours'`)
	require.NoError(t, err)

	// Only this invocation sees a loopback listener that never completes a Mongo handshake.
	var lc net.ListenConfig
	offline, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, offline.Close()) }()
	broken := f.Fixture
	broken.URI = "mongodb://" + offline.Addr().String() + "/?directConnection=true"
	disconnected := configFixture(t, broken)
	start := time.Now()
	var out bytes.Buffer
	err = run("recover", disconnected.path, "", strings.NewReader("{}"), &out)
	elapsed := time.Since(start)
	require.ErrorIs(t, err, settlement.ErrPending)
	require.Empty(t, out.Bytes())
	var state string
	var receipts, delivered, revoking int
	require.NoError(t, f.DB.QueryRowContext(ctx, `SELECT state,
 (SELECT count(*) FROM settlement_receipts),
 (SELECT count(*) FROM settlement_outbox WHERE delivered),
 (SELECT count(*) FROM pvp_settlements WHERE state='revoking')
 FROM payment_intents WHERE trans_id='late'`).Scan(&state, &receipts, &delivered, &revoking))
	t.Logf("elapsed=%s order=%s receipts=%d delivered=%d revoking=%d", elapsed, state, receipts, delivered, revoking)
	require.Equal(t, settlement.Arbitration, state)
	require.Equal(t, []int{2, 2, 8}, []int{receipts, delivered, revoking})
	require.Less(t, elapsed, 45*time.Second)
	f.call(t, "recover", "{}", nil)
	var cancelled int
	require.NoError(t, f.DB.QueryRowContext(ctx, `SELECT count(*),(SELECT count(*) FROM settlement_receipts)
 FROM pvp_settlements WHERE state='cancelled'`).Scan(&cancelled, &receipts))
	require.Equal(t, 8, cancelled)
	require.Equal(t, 2, receipts)
}
