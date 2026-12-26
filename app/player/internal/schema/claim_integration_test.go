//go:build integration

package schema

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const testBatch = "0123456789abcdef0123456789abcdef"

// Keep standalone integration tests independent of the parent workspace.
// The deployment audit checks this fixture against the actual creation SQL.
//
//go:embed testdata/management.sql
var managementDDL string

type claimFixture struct {
	admin, business, account *pgx.Conn
	cfg                      *conf.Data_Postgresql
	oid                      uint32
}

func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()
	dsn := testPostgres(t)
	ctx := t.Context()
	connect := func(options string) *pgx.Conn {
		conn, err := pgx.Connect(ctx, dsn+options)
		require.NoError(t, err)
		t.Cleanup(func() { closePostgres(conn) })
		return conn
	}
	admin := connect("user=fixture dbname=postgres")
	_, err := admin.Exec(ctx, "CREATE DATABASE pantheon")
	require.NoError(t, err)
	business := connect("user=fixture dbname=pantheon")
	_, err = business.Exec(ctx, grants+"SET ROLE pantheon_init;"+accountDDL+"RESET ROLE;")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, managementDDL)
	require.NoError(t, err)
	f := &claimFixture{admin: admin, business: business, account: connect("user=pantheon_init dbname=postgres"),
		cfg: &conf.Data_Postgresql{Source: dsn + "user=pantheon_init dbname=pantheon", Database: "pantheon"}}
	require.NoError(t, admin.QueryRow(ctx, `INSERT INTO public.storage_receipt
	SELECT true,$1,system_identifier::text,(SELECT oid FROM pg_database WHERE datname='pantheon'),1,'fixture'
	FROM pg_control_system() RETURNING db_oid`, testBatch).Scan(&f.oid))
	return f
}

func (f *claimFixture) accountStep(t *testing.T, complete bool) {
	t.Helper()
	q := `SELECT public.claim_schema($1,'account',$2)`
	if complete {
		q = `SELECT public.complete_schema($1,'account',$2,'','')`
	}
	var ok bool
	require.NoError(t, f.account.QueryRow(t.Context(), q, testBatch, f.oid).Scan(&ok))
	require.True(t, ok)
}

var originalIDs = mongoschema.Identity{User: [16]byte{0x01, 1: 0x2a, 15: 0xfe}, Spaces: [16]byte{0xfd, 15: 0x23}}

func installFixture(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
	return originalIDs, createPlayer(ctx, tx)
}

func TestClaimBackendSwitch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first, second := newClaimFixture(t), newClaimFixture(t)
	require.Equal(t, first.oid, second.oid)
	for _, f := range []*claimFixture{first, second} {
		f.accountStep(t, false)
		f.accountStep(t, true)
	}

	// Keep the business session open while the same Unix endpoint starts
	// routing new connections to another independently authorized cluster.
	endpoint := filepath.Join(t.TempDir(), "pg")
	host := first.business.Config().Host
	require.NoError(t, os.Symlink(host, endpoint))
	cfg := &conf.Data_Postgresql{Database: "pantheon", Source: strings.Replace(first.cfg.Source, host, endpoint, 1)}
	claim := playerClaim{batch: testBatch}
	err := postgres(ctx, cfg, initUser, func(ctx context.Context, tx pgx.Tx) error {
		require.NoError(t, os.Remove(endpoint))
		require.NoError(t, os.Symlink(second.admin.Config().Host, endpoint))
		err := claim.acquire(ctx, tx)
		require.NotNil(t, claim.admin)
		defer closePostgres(claim.admin)
		business, control := tx.Conn().PgConn(), claim.admin.PgConn()
		require.Equal(t, business.Conn().RemoteAddr().String(), control.Conn().RemoteAddr().String())
		var switched bool
		require.NoError(t, second.admin.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$1)
			AND NOT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$2)`, control.PID(), business.PID()).Scan(&switched))
		require.True(t, switched)
		return err
	})
	require.ErrorContains(t, err, "claim denied")
	for _, f := range []*claimFixture{first, second} {
		var unclaimed bool
		require.NoError(t, f.admin.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM schema_claim WHERE purpose='player')`).Scan(&unclaimed))
		require.True(t, unclaimed)
	}
}

func TestClaimBackendIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newClaimFixture(t)
	f.accountStep(t, false)
	f.accountStep(t, true)
	business, err := pgx.Connect(ctx, f.cfg.Source)
	require.NoError(t, err)
	defer closePostgres(business)

	start := func(conn *pgx.Conn) time.Time {
		t.Helper()
		var started time.Time
		require.NoError(t, f.account.QueryRow(ctx, "SELECT backend_start FROM pg_stat_activity WHERE pid=$1",
			conn.PgConn().PID()).Scan(&started))
		return started
	}
	reject := func(pid uint32, started time.Time) {
		t.Helper()
		var granted bool
		err := f.account.QueryRow(ctx, claimPlayerSQL, testBatch, f.oid, pid, started).Scan(&granted)
		require.ErrorIs(t, err, pgx.ErrNoRows)
	}
	reject(0, start(business))
	reject(business.PgConn().PID(), start(business).Add(time.Microsecond))
	reject(f.account.PgConn().PID(), start(f.account)) // Right role, wrong database.

	// Make the other role's backend_start visible so only its role differs.
	_, err = f.admin.Exec(ctx, "GRANT pg_read_all_stats TO pantheon_init")
	require.NoError(t, err)
	reject(f.business.PgConn().PID(), start(f.business))
	_, err = f.admin.Exec(ctx, "REVOKE pg_read_all_stats FROM pantheon_init")
	require.NoError(t, err)

	// No failed match consumed this batch. Use the normal Job grants again.
	require.NoError(t, initPlayer(ctx, f.cfg, testBatch, installFixture))
}

func TestClaimAndComplete(t *testing.T) {
	t.Parallel()
	f := newClaimFixture(t)
	ctx := t.Context()
	refuse := func(batch string) {
		t.Helper()
		err := initPlayer(ctx, f.cfg, batch, func(context.Context, pgx.Tx) (mongoschema.Identity, error) {
			t.Fatal("rejected claim reached DDL")
			return mongoschema.Identity{}, nil
		})
		require.Error(t, err)
	}
	refuse(testBatch)
	f.accountStep(t, false)
	refuse(testBatch)
	f.accountStep(t, true)
	refuse("1123456789abcdef0123456789abcdef")
	_, err := f.admin.Exec(ctx, "UPDATE storage_receipt SET db_oid=(SELECT oid FROM pg_database WHERE datname='postgres')")
	require.NoError(t, err)
	refuse(testBatch)
	_, err = f.admin.Exec(ctx, "UPDATE storage_receipt SET db_oid=$1", f.oid)
	require.NoError(t, err)

	err = initPlayer(ctx, f.cfg, testBatch, func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		var attempted bool
		require.NoError(t, f.admin.QueryRow(ctx, `SELECT status='attempted' AND backend_pid<>$1 AND users IS NULL AND spaces IS NULL
			FROM schema_claim WHERE purpose='player'`, int32(tx.Conn().PgConn().PID())).Scan(&attempted))
		require.True(t, attempted)
		return installFixture(ctx, tx)
	})
	require.NoError(t, err)
	var complete bool
	require.NoError(t, f.admin.QueryRow(ctx, `SELECT status='complete' AND db_oid=$1 AND run_id=$2
		AND users='012a00000000000000000000000000fe' AND spaces='fd000000000000000000000000000023'
		FROM schema_claim WHERE purpose='player'`, f.oid, testBatch).Scan(&complete))
	require.True(t, complete)
	refuse(testBatch)
}

func TestClaimSurvivesRollbackAndDisconnect(t *testing.T) {
	t.Parallel()
	f := newClaimFixture(t)
	ctx := t.Context()
	f.accountStep(t, false)
	f.accountStep(t, true)
	interrupted := errors.New("fixture interrupted after DDL")
	abort := func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		if err := createPlayer(ctx, tx); err != nil {
			return mongoschema.Identity{}, err
		}
		return mongoschema.Identity{}, interrupted
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- initPlayer(ctx, f.cfg, testBatch, abort) }()
	}
	first, second := <-results, <-results
	if errors.Is(second, interrupted) {
		first, second = second, first
	}
	require.ErrorIs(t, first, interrupted)
	require.ErrorContains(t, second, "claim denied")
	require.ErrorContains(t, initPlayer(ctx, f.cfg, testBatch, installFixture), "claim denied")
	var empty bool
	require.NoError(t, f.business.QueryRow(ctx, `SELECT to_regclass('public.orders') IS NULL AND to_regclass('public.player_directory') IS NULL`).Scan(&empty))
	require.True(t, empty)

	// A different, still authenticated backend cannot adopt a disconnected claim.
	other := playerClaim{admin: f.account, batch: testBatch, oid: f.oid}
	require.Error(t, other.complete(ctx, originalIDs))
	var attempted bool
	require.NoError(t, f.admin.QueryRow(ctx, `SELECT status='attempted' AND users IS NULL AND spaces IS NULL
		FROM schema_claim WHERE purpose='player'`).Scan(&attempted))
	require.True(t, attempted)
}

func TestCompletionRefusalAfterBusinessCommit(t *testing.T) {
	t.Parallel()
	f := newClaimFixture(t)
	ctx := t.Context()
	f.accountStep(t, false)
	f.accountStep(t, true)
	err := initPlayer(ctx, f.cfg, testBatch, func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		_, err := f.admin.Exec(ctx, "UPDATE storage_receipt SET postgres_id='changed'")
		require.NoError(t, err)
		return installFixture(ctx, tx)
	})
	require.ErrorContains(t, err, "completion denied")
	var committed, attempted bool
	require.NoError(t, f.business.QueryRow(ctx, `SELECT to_regclass('public.orders') IS NOT NULL AND to_regclass('public.player_directory') IS NOT NULL`).Scan(&committed))
	require.True(t, committed)
	require.NoError(t, f.admin.QueryRow(ctx, `SELECT status='attempted' FROM schema_claim WHERE purpose='player'`).Scan(&attempted))
	require.True(t, attempted)
}

func TestNoCompletionOnFailedCommit(t *testing.T) {
	t.Parallel()
	f := newClaimFixture(t)
	f.accountStep(t, false)
	f.accountStep(t, true)
	ctx := t.Context()
	err := initPlayer(ctx, f.cfg, testBatch, func(ctx context.Context, tx pgx.Tx) (mongoschema.Identity, error) {
		_, err := tx.Exec(ctx, `CREATE TABLE commit_failure(i int UNIQUE DEFERRABLE INITIALLY DEFERRED);
			INSERT INTO commit_failure VALUES (1),(1)`)
		require.NoError(t, err)
		return installFixture(ctx, tx)
	})
	require.ErrorContains(t, err, "transaction outcome unconfirmed")
	var attempted bool
	require.NoError(t, f.admin.QueryRow(ctx, `SELECT status='attempted' AND users IS NULL AND spaces IS NULL FROM schema_claim WHERE purpose='player'`).Scan(&attempted))
	require.True(t, attempted)
	require.ErrorContains(t, initPlayer(ctx, f.cfg, testBatch, installFixture), "claim denied")
}

// Exercise the real Job entry with a missing Mongo target. A later invocation
// cannot repeat initialization even though neither store contains Player data.
func TestInitDoesNotReplay(t *testing.T) {
	t.Setenv("PANTHEON_SCHEMA_MODE", "init")
	t.Setenv("PANTHEON_RUN_ID", testBatch)
	f := newClaimFixture(t)
	cfg := &conf.Data{Postgresql: f.cfg}
	require.ErrorContains(t, Init(t.Context(), cfg), "claim denied")
	f.accountStep(t, false)
	f.accountStep(t, true)
	require.ErrorContains(t, Init(t.Context(), cfg), "invalid MongoDB schema target")
	require.ErrorContains(t, Init(t.Context(), cfg), "claim denied")
}
