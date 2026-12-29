//go:build localpostgres

package settlement

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SQL projection can be replayed without a Mongo evidence collection.
// Use only a fresh cluster on a private Unix socket, never a configured DSN.
func projectionDB(t *testing.T) *pg.DB {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "projection-")
	require.NoError(t, err)
	run := func(cmd *exec.Cmd) {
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
			run(exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-w", "-m", "fast", "stop"))
		} else {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		require.NoError(t, os.RemoveAll(dir))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run(exec.CommandContext(ctx, "initdb", "-D", ".", "-U", "fixture", "--no-sync", "--auth-local=trust",
		"--auth-host=reject", "--locale=C", "--encoding=UTF8"))
	run(exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-l", "test.log", "-w", "-o",
		"-F -c listen_addresses= -c unix_socket_directories=. -p 5432", "start"))
	cfg, err := pgxpool.ParseConfig("host=" + dir + " port=5432 dbname=postgres user=fixture sslmode=disable pool_max_conns=8")
	require.NoError(t, err)
	require.Equal(t, dir, cfg.ConnConfig.Host)
	cfg.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version))
	require.Equal(t, 19, version/10000)
	return pg.NewDB(pool)
}

func TestLateResultAndDuplicateProjection(t *testing.T) {
	t.Parallel()
	db := projectionDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, "CREATE TABLE orders(store text, trans_id text)")
	require.NoError(t, err)
	require.NoError(t, Init(ctx, db, "local"))
	s, err := Open(ctx, db, "local", nil)
	require.NoError(t, err)
	terms := terms(17)
	require.NoError(t, s.insert(ctx, terms))
	won, err := (Agreement{terms, terms.PlayerA}).result()
	require.NoError(t, err)
	require.NoError(t, s.finalize(ctx, won))
	old := terms
	old.Generation--
	late, err := (Agreement{old, terms.PlayerB}).result()
	require.NoError(t, err)
	other, err := (Agreement{terms, terms.PlayerB}).result()
	require.NoError(t, err)

	// Race stale and duplicate results with independent outbox consumers.
	start := make(chan struct{})
	type outcome struct{ got, want error }
	results := make(chan outcome, 3+2*4)
	submit := func(want error, f func() error) {
		go func() {
			<-start
			results <- outcome{f(), want}
		}()
	}
	submit(ErrConflict, func() error { return s.finalize(ctx, late) })
	submit(ErrConflict, func() error { return s.finalize(ctx, other) })
	submit(nil, func() error { return s.finalize(ctx, won) })
	for _, uid := range []int64{terms.PlayerA, terms.PlayerB} {
		d := delivery{"pvp", s.key(terms), uid}
		for range 4 {
			submit(nil, func() error { return s.project(ctx, d) })
		}
	}
	close(start)
	for range cap(results) {
		r := <-results
		assert.ErrorIs(t, r.got, r.want)
	}

	m, err := s.Get(ctx, terms.MatchID)
	require.NoError(t, err)
	require.Equal(t, Settled, m.State)
	require.Equal(t, &won, m.Result)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM settlement_outbox").Scan(&count))
	require.Equal(t, 2, count)
	for uid, expected := range map[int64]int64{terms.PlayerA: 10, terms.PlayerB: -10} {
		var points int64
		err := db.QueryRowContext(ctx, `SELECT p.points::bigint FROM settlement_outbox o
 JOIN settlement_receipts r USING(source,business_id,uid)
 JOIN settlement_projection p USING(uid)
 WHERE o.source='pvp' AND o.business_id=$1 AND o.uid=$2 AND o.delivered
 AND o.points=r.points AND r.points=p.points AND p.cents=0`, m.Key, uid).Scan(&points)
		require.NoError(t, err)
		require.Equal(t, expected, points)
	}
}
