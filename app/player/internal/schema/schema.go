// Package schema keeps the one-shot Player bootstrap separate from normal startup.
package schema

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/app/user/directory"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/jackc/pgx/v5"
)

const (
	runtimeUser = "pantheon"
	initUser    = "pantheon_init"
)

func Verify(ctx context.Context, c *conf.Data) error {
	if err := postgres(ctx, c.GetPostgresql(), runtimeUser, checkPlayer); err != nil {
		return err
	}
	m := c.GetMongo()
	return mongoschema.Verify(ctx, m.GetSource(), m.GetDatabase())
}

// Init is only for the Job scheduled after the same batch's Account Job.
// Keep the PG changes uncommitted until MongoDB confirms both collections.
// A partial or uncertain outcome is never repaired by replaying the Job.
func Init(ctx context.Context, c *conf.Data) error {
	if os.Getenv("PANTHEON_SCHEMA_MODE") != "init" {
		return errors.New("explicit Player schema initialization required")
	}
	batch := os.Getenv("PANTHEON_RUN_ID")
	return initPlayer(ctx, c.GetPostgresql(), batch, func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		m := c.GetMongo()
		return mongoschema.Init(ctx, m.GetSource(), m.GetDatabase(), func() error {
			return createPlayer(ctx, tx)
		})
	})
}

func createPlayer(ctx context.Context, tx pgx.Tx) error {
	const grants = `
GRANT SELECT, INSERT, UPDATE ON public.player_directory TO pantheon;
GRANT SELECT, INSERT, UPDATE (ack, ack_at) ON public.orders TO pantheon;`
	if _, err := tx.Exec(ctx, directory.Schema+pkg.OrdersSchema+grants); err != nil {
		return errors.New("player table creation failed")
	}
	return checkPlayer(ctx, tx)
}

func postgres(ctx context.Context, c *conf.Data_Postgresql, role string, work func(context.Context, pgx.Tx) error) error {
	if c.GetDatabase() != "pantheon" || c.GetSource() == "" {
		return errors.New("missing Player PostgreSQL target")
	}
	cfg, err := pgx.ParseConfig(c.Source)
	if err != nil || cfg.Database != c.Database || cfg.User != role {
		return errors.New("invalid Player PostgreSQL target")
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return errors.New("player PostgreSQL connection failed")
	}
	defer closePostgres(conn)

	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if role == initUser {
		opts = pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		return errors.New("player schema transaction failed")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if err := preflight(ctx, tx, role); err != nil {
		return err
	}
	if err := work(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("player schema transaction outcome unconfirmed")
	}
	return nil
}

func closePostgres(conn *pgx.Conn) {
	cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = conn.Close(cleanup)
}
