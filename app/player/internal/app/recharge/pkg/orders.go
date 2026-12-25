package pkg

import (
	"context"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
)

// The store and provider transaction ID identify one immutable entitlement.
// Existing installations with duplicate keys must reconcile before startup.
func EnsureOrders(db *pg.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS orders (
   store TEXT NOT NULL, trans_id TEXT NOT NULL, uid BIGINT NOT NULL,
   ack INTEGER NOT NULL, ack_at BIGINT NOT NULL DEFAULT 0, info JSONB NOT NULL)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS orders_transaction ON orders(store,trans_id)`,
		`CREATE INDEX IF NOT EXISTS orders_uid ON orders(uid)`,
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}
