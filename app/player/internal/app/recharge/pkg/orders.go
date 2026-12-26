package pkg

import (
	"context"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
)

const (
	ordersTable = `orders (
   store TEXT NOT NULL, trans_id TEXT NOT NULL, uid BIGINT NOT NULL,
   ack INTEGER NOT NULL, ack_at BIGINT NOT NULL DEFAULT 0, info JSONB NOT NULL);`
	transactionIndex = "orders_transaction ON orders(store,trans_id);"
	uidIndex         = "orders_uid ON orders(uid);"

	// The store and transaction ID identify one immutable entitlement.
	// Player requires public as its current schema. The explicit settlement
	// command retains its configured search path and idempotent initialization.
	OrdersSchema = "CREATE TABLE " + ordersTable + "CREATE UNIQUE INDEX " + transactionIndex + "CREATE INDEX " + uidIndex
	ensureOrders = "CREATE TABLE IF NOT EXISTS " + ordersTable +
		"CREATE UNIQUE INDEX IF NOT EXISTS " + transactionIndex + "CREATE INDEX IF NOT EXISTS " + uidIndex
)

// EnsureOrders is reserved for explicit settlement setup. Execute the whole
// batch in one implicit transaction so a failed unique index leaves no new table.
func EnsureOrders(db *pg.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, ensureOrders)
	return err
}
