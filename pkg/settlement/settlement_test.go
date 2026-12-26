package settlement

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func terms(id int64) Terms {
	return Terms{MatchID: id, PlayerA: 3, PlayerB: 4, Points: 10, Rule: "zero-sum-v1", Generation: 2, Epoch: 3, BootID: "a", ActivationID: "b", Version: 5}
}

func TestSettle(t *testing.T) {
	t.Parallel()
	m := Match{Terms: terms(17), Key: "test/17", State: Pending}
	a := Agreement{m.Terms, 4}
	got, err := m.check(a)
	require.NoError(t, err)
	require.Equal(t, int64(-10), got.DeltaA)
	require.Equal(t, int64(10), got.DeltaB)
	m.State, m.Result, m.Digest = Settled, &got, m.digest(4)
	again, err := m.check(a)
	require.NoError(t, err)
	require.Equal(t, got, again)
	for _, mutate := range []func(*Agreement){
		func(a *Agreement) { a.Winner = 3 }, func(a *Agreement) { a.Points++ }, func(a *Agreement) { a.PlayerA = 5 },
		func(a *Agreement) { a.PlayerA, a.PlayerB = a.PlayerB, a.PlayerA }, func(a *Agreement) { a.Version++ },
		func(a *Agreement) { a.Epoch++ }, func(a *Agreement) { a.BootID = "c" }, func(a *Agreement) { a.ActivationID = "c" },
		func(a *Agreement) { a.Generation++ }, func(a *Agreement) { a.Rule = "unsupported" },
	} {
		other := a
		mutate(&other)
		_, err = m.check(other)
		require.ErrorIs(t, err, ErrConflict)
	}
	for _, mutate := range []func(*Agreement){
		func(a *Agreement) { a.MatchID = 0 }, func(a *Agreement) { a.PlayerB = 3 }, func(a *Agreement) { a.Winner = 5 },
		func(a *Agreement) { a.Points = -1 }, func(a *Agreement) { a.PlayerA = 0 }, func(a *Agreement) { a.Generation = 0 },
	} {
		bad := a
		mutate(&bad)
		_, err = bad.result()
		require.ErrorIs(t, err, ErrInvalid)
	}
	require.Equal(t, got, *m.Result)
}

func TestEvidence(t *testing.T) {
	t.Parallel()
	m := Match{Terms: terms(1), Key: "a", State: Pending}
	closed := true
	var draw int64
	d := document{m.Key, m.Terms, m.Version + 1, &closed, &draw, false, m.digest(0)}
	r, err := d.verify(m)
	require.NoError(t, err)
	require.Zero(t, r.DeltaA)
	require.Zero(t, r.DeltaB)
	for _, mutate := range []func(*document){
		func(v *document) { v.Terms.Epoch++ }, func(v *document) { v.Closed = nil }, func(v *document) { v.Winner = nil },
		func(v *document) { v.ID = "b" }, func(v *document) { v.Digest = m.digest(3) }, func(v *document) { v.Version-- },
	} {
		other := d
		mutate(&other)
		_, err = other.verify(m)
		require.ErrorIs(t, err, ErrConflict)
	}
}

func BenchmarkEvidenceVerify(b *testing.B) {
	m := Match{Terms: terms(1), Key: "a", State: Pending}
	closed, winner := true, int64(3)
	d := document{m.Key, m.Terms, m.Version + 1, &closed, &winner, false, m.digest(3)}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := d.verify(m); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRevokingIsNotTerminal(t *testing.T) {
	t.Parallel()
	m := Match{Terms: terms(7), State: Revoking}
	a := Agreement{m.Terms, 3}
	got, err := m.check(a)
	require.ErrorIs(t, err, ErrPending)
	require.NotErrorIs(t, err, ErrCancelled)
	require.Zero(t, got)
	m.State = Cancelled
	got, err = m.check(a)
	require.ErrorIs(t, err, ErrCancelled)
	require.NotErrorIs(t, err, ErrPending)
	require.Zero(t, got)
}
