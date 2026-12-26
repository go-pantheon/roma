//go:build integration

package data_test

import (
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	admin "github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/data"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestPostgresOrder(t *testing.T) {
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
	require.NoError(t, pkg.EnsureOrders(db))
	repo, err := data.NewOrderPgRepo(db, slog.Default())
	require.NoError(t, err)
	id := fmt.Sprint(time.Now().UnixNano())
	o := domain.Order{UID: 42, Store: pkg.StoreGoogle, TransID: id, Info: domain.OrderInfo{
		Purchase:    domain.Purchase{Token: "token", App: "game", ProductID: "1", PurchasedMS: 1700000000123},
		Entitlement: domain.Entitlement{ProductID: 1, Cents: 99, Prize: map[int64]uint64{1: 1000}},
	}}
	_, err = repo.Get(ctx, o.Store, id)
	require.ErrorIs(t, err, rechargeerrs.ErrNotFound)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range cap(errs) {
		wg.Go(func() {
			candidate := o
			candidate.UID += int64(i % 2)
			errs <- repo.InsertIfAbsent(ctx, candidate)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := repo.Get(ctx, o.Store, id)
	require.NoError(t, err)
	require.Contains(t, []int64{42, 43}, got.UID)
	require.Equal(t, o.Info, got.Info)
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE store=$1 AND trans_id=$2", o.Store, id).Scan(&n))
	require.Equal(t, 1, n)
	gm, err := admin.NewOrderPgRepo(db, slog.Default())
	require.NoError(t, err)
	view, err := gm.GetByID(ctx, o.Store, id)
	require.NoError(t, err)
	require.Equal(t, "1", view.Info.ProductId)
	require.Equal(t, int64(1700000000), view.Info.PurchasedAt)
	require.Error(t, gm.UpdateAckStateByID(ctx, o.Store, id, dbv1.OrderAckState_ORDER_ACK_STATE_GM_CANCELED))
	_, err = pool.Exec(ctx, `INSERT INTO orders (uid,store,trans_id,ack,info) VALUES (42,$1,$2,3,'{"purchased_at":1234}')`, o.Store, id+"old")
	require.NoError(t, err)
	_, err = repo.Get(ctx, o.Store, id+"old")
	require.ErrorIs(t, err, rechargeerrs.ErrConflict)
	snapshot, err := gm.GetByID(ctx, o.Store, id+"old")
	require.NoError(t, err)
	require.EqualValues(t, 1234, snapshot.Info.PurchasedAt)
}
