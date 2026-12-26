//go:build integration

package settlement

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/settlement/settletest"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func testService(t testing.TB) *Service {
	t.Helper()
	f := settletest.New(t)
	ctx := t.Context()
	_, err := f.DB.ExecContext(ctx, "CREATE TABLE orders(store text, trans_id text)")
	require.NoError(t, err)
	require.NoError(t, Init(ctx, f.DB, f.Name))
	_, err = Open(ctx, f.DB, "other", nil)
	require.ErrorIs(t, err, ErrConflict)
	s, err := Open(ctx, f.DB, f.Name, NewEvidence(f.Mongo))
	require.NoError(t, err)
	return s
}

func TestConcurrentPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := testService(t)
	a := terms(1)
	_, err := s.Get(ctx, a.MatchID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.Settle(ctx, Agreement{a, 4})
	require.ErrorIs(t, err, ErrNotFound)
	m, err := s.Register(ctx, a)
	require.NoError(t, err)
	_, err = s.Register(ctx, a)
	require.NoError(t, err)
	other := a
	other.Generation++
	_, err = s.Register(ctx, other)
	require.ErrorIs(t, err, ErrConflict)
	_, err = s.Cancel(ctx, 1, other.Generation)
	require.ErrorIs(t, err, ErrConflict)
	var wg sync.WaitGroup
	type reply struct {
		winner int64
		result Result
		err    error
	}
	replies := make(chan reply, 24)
	for i := range cap(replies) {
		wg.Go(func() {
			winner := int64(3 + i%2)
			result, err := s.Settle(ctx, Agreement{a, winner})
			replies <- reply{winner, result, err}
		})
	}
	wg.Wait()
	close(replies)
	restarted, err := Open(ctx, s.db, s.scope, s.evidence)
	require.NoError(t, err)
	stored, err := restarted.Get(ctx, a.MatchID)
	require.NoError(t, err)
	require.NotNil(t, stored.Result)
	require.Contains(t, []int64{3, 4}, stored.Result.Winner)
	for r := range replies {
		if r.winner == stored.Result.Winner {
			require.NoError(t, r.err)
			require.Equal(t, *stored.Result, r.result)
		} else {
			require.ErrorIs(t, r.err, ErrConflict)
			require.Zero(t, r.result)
		}
	}
	after, err := s.Cancel(ctx, 1, a.Generation)
	require.NoError(t, err)
	require.Equal(t, stored, after)
	// An expired writer may only resolve by reading a previously committed result.
	expired, cancel := context.WithCancel(ctx)
	cancel()
	got, err := s.confirm(expired, *stored.Result)
	require.NoError(t, err)
	require.Equal(t, *stored.Result, got)
	var doc document
	require.NoError(t, s.evidence.c.FindOne(ctx, bson.M{"_id": m.Key}).Decode(&doc))
	require.Equal(t, a.Version+1, doc.Version)
	require.Equal(t, stored.Digest, doc.Digest)
	require.Equal(t, stored.Result.Winner, *doc.Winner)
}

func TestCancellationRace(t *testing.T) {
	t.Parallel()
	s := testService(t)
	ctx := t.Context()
	for id := int64(1); id <= 8; id++ {
		a := terms(id)
		m, err := s.Register(ctx, a)
		require.NoError(t, err)
		require.NoError(t, s.evidence.seal(ctx, m, 3))
		if id == 1 {
			_, err = s.Register(ctx, a)
			require.ErrorIs(t, err, ErrPending)
			_, err = s.Cancel(ctx, id, a.Generation)
			require.NoError(t, err)
		}
		var wg sync.WaitGroup
		var cancelled Match
		var cancelErr, scanErr error
		errs := make([]error, 8)
		wg.Go(func() { cancelled, cancelErr = s.Cancel(ctx, a.MatchID, a.Generation) })
		wg.Go(func() { _, scanErr = s.Recover(ctx) })
		for i := range errs {
			wg.Go(func() { _, errs[i] = s.Settle(ctx, Agreement{a, 3}) })
		}
		wg.Wait()
		require.NoError(t, cancelErr)
		require.NoError(t, scanErr)
		row, err := s.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, row, cancelled)
		if id == 1 {
			require.Equal(t, Cancelled, row.State)
		}
		var n int
		require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM settlement_outbox WHERE business_id=$1", m.Key).Scan(&n))
		if row.State == Cancelled {
			require.Zero(t, n)
			for _, err := range errs {
				if id != 1 && errors.Is(err, ErrPending) {
					require.NotErrorIs(t, err, ErrCancelled)
					_, err = s.Settle(ctx, Agreement{a, 3})
				}
				require.ErrorIs(t, err, ErrCancelled)
			}
			_, err = s.Settle(ctx, Agreement{a, 3})
			require.ErrorIs(t, err, ErrCancelled)
		} else {
			require.Equal(t, Settled, row.State)
			require.Equal(t, 2, n)
			for _, err := range errs {
				require.NoError(t, err)
			}
		}
	}
}

func TestRecoveryRotationAndArbitration(t *testing.T) {
	t.Parallel()
	s := testService(t)
	ctx := t.Context()
	for id := int64(1); id <= 18; id++ {
		m, err := s.Register(ctx, terms(id))
		require.NoError(t, err)
		if id == 18 {
			require.NoError(t, s.evidence.seal(ctx, m, 4))
		}
	}
	_, err := s.db.ExecContext(ctx, "UPDATE pvp_settlements SET created_at=now()-interval '25 hours' WHERE match_id=1")
	require.NoError(t, err)
	for range 2 {
		_, err = s.Recover(ctx)
		require.NoError(t, err)
	}
	for id, state := range map[int64]string{1: Arbitration, 2: Pending, 18: Settled} {
		m, err := s.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, state, m.State)
	}
	r, err := Agreement{terms(2), 3}.result()
	require.NoError(t, err)
	expired, cancel := context.WithCancel(ctx)
	cancel()
	got, err := s.confirm(expired, r)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrPending)
	require.Zero(t, got)
}

func BenchmarkRegisterAndSettle(b *testing.B) {
	s := testService(b)
	ctx := b.Context()
	var id int64
	for b.Loop() {
		id++
		a := terms(id)
		if _, err := s.Register(ctx, a); err != nil {
			b.Fatal(err)
		}
		if _, err := s.Settle(ctx, Agreement{a, 3}); err != nil {
			b.Fatal(err)
		}
	}
}

// The old owner already passed its initial PostgreSQL read before cancellation.
func TestRevokeBeforeFirstSeal(t *testing.T) {
	t.Parallel()
	s := testService(t)
	ctx := t.Context()
	a := terms(7)
	before, err := s.Register(ctx, a)
	require.NoError(t, err)
	after, err := s.Cancel(ctx, a.MatchID, a.Generation)
	require.NoError(t, err)
	require.Equal(t, Cancelled, after.State)
	require.ErrorIs(t, s.evidence.seal(ctx, before, 3), ErrCancelled)
	_, err = s.Settle(ctx, Agreement{a, 3})
	require.ErrorIs(t, err, ErrCancelled)
	replacement := a
	replacement.Generation++
	replacement.Epoch++
	replacement.BootID = "replacement"
	_, err = s.Register(ctx, replacement)
	require.ErrorIs(t, err, ErrConflict)
	var doc document
	require.NoError(t, s.evidence.c.FindOne(ctx, bson.M{"_id": before.Key}).Decode(&doc))
	require.True(t, *doc.Closed)
	require.Nil(t, doc.Winner)
	var n int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM settlement_outbox").Scan(&n))
	require.Zero(t, n)
}

func TestResumeRevocation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := testService(t)
	for id := int64(1); id <= 3; id++ {
		a := terms(id)
		require.NoError(t, s.insert(ctx, a))
		m, err := s.Get(ctx, id)
		require.NoError(t, err)
		if id > 1 {
			require.NoError(t, s.evidence.prepare(ctx, m))
		}
		_, err = s.db.ExecContext(ctx, "UPDATE pvp_settlements SET state='revoking' WHERE match_id=$1", id)
		require.NoError(t, err)
		if id == 3 {
			require.NoError(t, s.evidence.revoke(ctx, m))
		}
		_, err = s.Recover(ctx)
		require.NoError(t, err)
		after, err := s.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, Cancelled, after.State)
		require.ErrorIs(t, s.evidence.prepare(ctx, m), ErrCancelled)
		require.ErrorIs(t, s.evidence.seal(ctx, m, 3), ErrCancelled)
	}
}

func TestEvidenceCAS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := testService(t)
	m, err := s.Register(ctx, terms(22))
	require.NoError(t, err)
	for _, mutate := range []func(*Match){
		func(v *Match) { v.Epoch++ }, func(v *Match) { v.BootID = "old" }, func(v *Match) { v.ActivationID = "old" },
		func(v *Match) { v.Version-- }, func(v *Match) { v.Generation-- }, func(v *Match) { v.PlayerA = 5 },
	} {
		stale := m
		mutate(&stale)
		require.ErrorIs(t, s.evidence.seal(ctx, stale, 4), ErrConflict)
	}
	_, err = s.evidence.read(ctx, m)
	require.ErrorIs(t, err, ErrPending)
	r, err := s.Settle(ctx, Agreement{m.Terms, 3})
	require.NoError(t, err)
	require.EqualValues(t, 3, r.Winner)
}

func TestRollbackAndDuplicateDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := testService(t)
	a := terms(61)
	m, err := s.Register(ctx, a)
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, "ALTER TABLE settlement_outbox ADD CONSTRAINT fail_once CHECK (uid<>4)")
	require.NoError(t, err)
	got, err := s.Settle(ctx, Agreement{a, 4})
	require.ErrorIs(t, err, ErrPending)
	require.Zero(t, got)
	pending, err := s.Get(ctx, a.MatchID)
	require.NoError(t, err)
	require.Equal(t, Pending, pending.State)
	require.Nil(t, pending.Result)
	_, err = s.db.ExecContext(ctx, "ALTER TABLE settlement_outbox DROP CONSTRAINT fail_once")
	require.NoError(t, err)
	require.NoError(t, s.recoverMatch(ctx, a.MatchID))
	var wg sync.WaitGroup
	errs := make([]error, 12)
	for i := range errs {
		wg.Go(func() { errs[i] = s.project(ctx, delivery{"pvp", m.Key, 3}) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	var score, n int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT points,(SELECT count(*) FROM settlement_receipts WHERE uid=3)
 FROM settlement_projection WHERE uid=3`).Scan(&score, &n))
	require.Equal(t, -10, score)
	require.Equal(t, 1, n)
}

// One blocked cancellation must not keep a sealed neighbor from reaching the
// outbox and projection in the same recovery round.
func TestRecoverySlowRevocation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := testService(t)
	_, err := s.Register(ctx, terms(1))
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `UPDATE pvp_settlements SET state='revoking' WHERE match_id=1;
 CREATE FUNCTION slow_cancel() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_sleep(10); RETURN NEW; END $$;
 CREATE TRIGGER slow_cancel BEFORE UPDATE OF state ON pvp_settlements
 FOR EACH ROW WHEN (NEW.match_id=1 AND NEW.state='cancelled') EXECUTE FUNCTION slow_cancel()`)
	require.NoError(t, err)
	m, err := s.Register(ctx, terms(2))
	require.NoError(t, err)
	require.NoError(t, s.evidence.seal(ctx, m, 4))
	round, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	batch, err := s.Recover(round)
	require.Error(t, err)
	require.NoError(t, round.Err())
	require.Equal(t, Batch{Examined: 2, Delivered: 2}, batch)
	blocked, err := s.Get(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, Revoking, blocked.State)
	_, err = s.Settle(ctx, Agreement{blocked.Terms, 3})
	require.ErrorIs(t, err, ErrPending)
	neighbor, err := s.Get(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, Settled, neighbor.State)
	require.EqualValues(t, 4, neighbor.Result.Winner)
	_, err = s.db.ExecContext(ctx, "DROP TRIGGER slow_cancel ON pvp_settlements")
	require.NoError(t, err)
	batch, err = s.Recover(ctx)
	require.NoError(t, err)
	require.Equal(t, Batch{Examined: 1}, batch)
	completed, err := s.Get(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, Cancelled, completed.State)
}

func BenchmarkRecoveryPage(b *testing.B) {
	s := testService(b)
	ctx := b.Context()
	for id := int64(1); id <= 16; id++ {
		if _, err := s.Register(ctx, terms(id)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		batch, err := s.Recover(ctx)
		if err != nil || batch.Examined != 16 || batch.Delivered != 0 {
			b.Fatalf("recover: batch=%+v err=%v", batch, err)
		}
	}
}
