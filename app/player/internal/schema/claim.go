package schema

import (
	"context"
	"encoding/hex"
	"errors"
	"regexp"

	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/jackc/pgx/v5"
)

var runIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// A claim belongs to one physical postgres backend. Both statements run in
// autocommit, outside the transaction on the pantheon connection. The definer
// functions check the system ID, receipt, Account completion and backend owner.
type playerClaim struct {
	admin *pgx.Conn
	batch string
	oid   uint32
}

func (c *playerClaim) acquire(ctx context.Context, tx pgx.Tx) error {
	const target = `SELECT oid FROM pg_catalog.pg_database
WHERE datname=pg_catalog.current_database() AND datname='pantheon'`
	if err := tx.QueryRow(ctx, target).Scan(&c.oid); err != nil || c.oid == 0 {
		return errors.New("player database identity unconfirmed")
	}
	business := tx.Conn()
	cfg := business.Config()
	cfg.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return errors.New("player schema control connection failed")
	}
	c.admin = admin
	if admin.PgConn().Conn().RemoteAddr().String() != business.PgConn().Conn().RemoteAddr().String() {
		return errors.New("player schema control target mismatch")
	}
	const claim = `SELECT public.claim_schema($1::text,'player'::text,$2::oid)`
	var granted bool
	if err := admin.QueryRow(ctx, claim, c.batch, c.oid).Scan(&granted); err != nil || !granted {
		return errors.New("player schema claim denied or unconfirmed")
	}
	return nil
}

func (c *playerClaim) complete(ctx context.Context, ids mongoschema.Identity) error {
	const finish = `SELECT public.complete_schema($1::text,'player'::text,$2::oid,$3::text,$4::text)`
	var done bool
	err := c.admin.QueryRow(ctx, finish, c.batch, c.oid,
		hex.EncodeToString(ids.User[:]), hex.EncodeToString(ids.Spaces[:])).Scan(&done)
	if err != nil || !done {
		return errors.New("player schema completion denied or unconfirmed")
	}
	return nil
}

func initPlayer(ctx context.Context, cfg *conf.Data_Postgresql, batch string,
	install func(context.Context, pgx.Tx) (mongoschema.Identity, error)) error {
	if !runIDPattern.MatchString(batch) {
		return errors.New("invalid player schema batch")
	}
	claim := playerClaim{batch: batch}
	defer func() {
		if claim.admin != nil {
			closePostgres(claim.admin)
		}
	}()
	var ids mongoschema.Identity
	err := postgres(ctx, cfg, initUser, func(ctx context.Context, tx pgx.Tx) error {
		if err := claim.acquire(ctx, tx); err != nil {
			return err
		}
		original, err := install(ctx, tx)
		if err != nil {
			return err
		}
		if !original.Valid() {
			return errors.New("invalid initialized collection identities")
		}
		ids = original
		return nil
	})
	if err != nil {
		return err
	}
	// Only a confirmed business commit can advance attempted to complete.
	return claim.complete(ctx, ids)
}
