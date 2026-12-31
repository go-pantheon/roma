// Package schema keeps the one-shot Player bootstrap separate from normal startup.
package schema

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/app/user/directory"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/jackc/pgx/v5"
)

const (
	runtimeUser = "pantheon"
	initUser    = "pantheon_init"
)

func Verify(ctx context.Context, c *conf.Data) error {
	target, err := startup.StorageTargetFromEnv()
	if err != nil {
		return err
	}
	return VerifyForTarget(ctx, c, target)
}

// VerifyForTarget verifies the shared PostgreSQL player schema (read-only) and
// the logical-server-scoped MongoDB database, privileges, and collection UUIDs.
func VerifyForTarget(ctx context.Context, c *conf.Data, target startup.StorageTarget) error {
	if err := postgres(ctx, c.GetPostgresql(), runtimeUser, checkPlayer); err != nil {
		return err
	}
	m := c.GetMongo()
	return mongoschema.VerifyForTarget(ctx, m.GetSource(), m.GetDatabase(), mongoschema.TargetFromStorage(target))
}

// Init is only for the Job scheduled after the same batch's Account Job.
// Keep the PG changes uncommitted until MongoDB confirms both collections.
// A partial or uncertain outcome is never repaired by replaying the Job.
//
// In multi-SID mode, SID 1 performs the single shared PostgreSQL + pantheon
// MongoDB bootstrap; secondary servers (SID > 1) verify the already-initialized
// PostgreSQL schema read-only and then initialize only their isolated empty
// pantheon_sN MongoDB database with pantheon_sN_init.
func Init(ctx context.Context, c *conf.Data) error {
	if os.Getenv("PANTHEON_SCHEMA_MODE") != "init" {
		return errors.New("explicit Player schema initialization required")
	}
	target, err := startup.StorageTargetFromEnv()
	if err != nil {
		return err
	}
	return InitForTarget(ctx, c, target)
}

// InitForTarget executes primary or secondary logical-server initialization for
// target while enforcing the explicit PANTHEON_SCHEMA_MODE=init precondition.
// Secondary logical servers emit their initialized PANTHEON_USER_UUID and
// PANTHEON_SPACES_UUID lines to stdout upon confirmation.
func InitForTarget(ctx context.Context, c *conf.Data, target startup.StorageTarget) error {
	if os.Getenv("PANTHEON_SCHEMA_MODE") != "init" {
		return errors.New("explicit Player schema initialization required")
	}
	mongoTarget := mongoschema.TargetFromStorage(target)
	if target.IsSecondary() {
		return initSecondary(ctx, c, mongoTarget, os.Stdout)
	}
	batch := os.Getenv("PANTHEON_RUN_ID")
	return initPlayer(ctx, c.GetPostgresql(), batch, func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		m := c.GetMongo()
		return mongoschema.InitForTarget(ctx, m.GetSource(), m.GetDatabase(), mongoTarget, func() error {
			return createPlayer(ctx, tx)
		})
	})
}

func initSecondary(ctx context.Context, c *conf.Data, mongoTarget mongoschema.Target, out io.Writer) error {
	m := c.GetMongo()
	if err := mongoschema.ValidateInitTarget(m.GetSource(), m.GetDatabase(), mongoTarget); err != nil {
		return err
	}
	if err := postgres(ctx, c.GetPostgresql(), runtimeUser, checkPlayer); err != nil {
		return err
	}
	ids, err := mongoschema.InitForTarget(ctx, m.GetSource(), m.GetDatabase(), mongoTarget, nil)
	if err != nil {
		return err
	}
	return writeSecondaryIdentity(out, ids)
}

func writeSecondaryIdentity(out io.Writer, ids mongoschema.Identity) error {
	lines, err := ids.FormatEnvLines()
	if err != nil {
		return errors.New("invalid initialized collection identities")
	}
	if out == nil {
		return errors.New("missing secondary schema identity output")
	}
	if _, err := io.WriteString(out, lines); err != nil {
		return errors.New("failed to emit initialized collection identities")
	}
	return nil
}

func createPlayer(ctx context.Context, tx pgx.Tx) error {
	const grants = `
GRANT SELECT, INSERT, UPDATE ON public.player_directory TO pantheon;
GRANT SELECT, INSERT, UPDATE (ack, ack_at) ON public.orders TO pantheon;
GRANT SELECT, INSERT, UPDATE ON public.player_timers TO pantheon;`
	if _, err := tx.Exec(ctx, directory.Schema+pkg.OrdersSchema+timers.Schema+grants); err != nil {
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
