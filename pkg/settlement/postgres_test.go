//go:build integration

package settlement

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestConcurrentPostgres(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("ROMA_SETTLEMENT_TEST_DSN")
	require.NotEmpty(t, dsn, "ROMA_SETTLEMENT_TEST_DSN is required for integration")
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "roma_settlement_test", cfg.ConnConfig.Database)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	db := pg.NewDB(pool)
	s, err := NewPostgres(ctx, db)
	require.NoError(t, err)
	id := time.Now().UnixNano()
	_, err = s.Get(ctx, id)
	require.ErrorIs(t, err, ErrNotFound)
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
			result, err := s.Settle(ctx, Agreement{id, 3, 4, winner, 50})
			replies <- reply{winner, result, err}
		})
	}
	wg.Wait()
	close(replies)
	restarted, err := NewPostgres(ctx, db)
	require.NoError(t, err)
	stored, err := restarted.Get(ctx, id)
	require.NoError(t, err)
	require.Contains(t, []int64{3, 4}, stored.Winner)
	for r := range replies {
		if r.winner == stored.Winner {
			require.NoError(t, r.err)
			require.Equal(t, stored, r.result)
		} else {
			require.ErrorIs(t, r.err, ErrConflict)
			require.Zero(t, r.result)
		}
	}
}
