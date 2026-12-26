// Package directory indexes committed player names. Mongo remains authoritative.
package directory

import (
	"context"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
)

type Index struct {
	db    *pg.DB
	scope string
}

func New(db *pg.DB, scope string) *Index {
	return &Index{db: db, scope: scope}
}

// Serialize concurrent startup DDL in one implicit transaction.
func (d *Index) Init(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('player_directory'));
CREATE TABLE IF NOT EXISTS player_directory (
 scope text NOT NULL, id bigint NOT NULL CHECK (id > 0),
 version bigint NOT NULL DEFAULT 0 CHECK (version >= 0),
 name bytea,
 PRIMARY KEY(scope,id), CHECK ((version=0) = (name IS NULL))
);
CREATE INDEX IF NOT EXISTS player_directory_name ON player_directory(scope,name,id) WHERE version>0`)
	return err
}

// Register before the first checkpoint so a crash after the Mongo commit cannot hide the ID.
func (d *Index) Register(ctx context.Context, id int64) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO player_directory(scope,id) VALUES ($1,$2)
 ON CONFLICT DO NOTHING`, d.scope, id)
	return err
}

func (d *Index) Publish(ctx context.Context, id, version int64, name string) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO player_directory(scope,id,version,name) VALUES ($1,$2,$3,$4)
 ON CONFLICT(scope,id) DO UPDATE SET version=excluded.version,name=excluded.name
 WHERE player_directory.version < excluded.version`, d.scope, id, version, []byte(name))
	return err
}

type Candidate struct {
	ID   int64
	Name []byte
	Last int64
}

// Freeze the upper ID at the start of each pass so new registrations cannot
// starve lower keys. Scanning the index never writes a timestamp per player.
func (d *Index) Next(ctx context.Context, after, last int64) ([]Candidate, error) {
	rows, err := d.db.QueryContext(ctx, `WITH ceiling AS (
 SELECT coalesce(nullif($3::bigint,0), (SELECT max(id) FROM player_directory WHERE scope=$1)) AS last_id)
 SELECT id,name,last_id FROM player_directory,ceiling
 WHERE scope=$1 AND id>$2 AND id<=last_id ORDER BY id LIMIT 8`, d.scope, after, last)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Candidate])
}

// Count and page share a snapshot, including pages past the end.
func (d *Index) Page(ctx context.Context, start, limit int64, name *string) ([]int64, int64, error) {
	var match []byte
	if name != nil {
		match = []byte(*name)
	}
	var ids []int64
	var total int64
	err := d.db.QueryRowContext(ctx, `WITH matching AS NOT MATERIALIZED (
 SELECT id FROM player_directory WHERE scope=$1 AND version>0 AND ($2::bytea IS NULL OR name=$2))
 SELECT ARRAY(SELECT id FROM matching ORDER BY id ASC LIMIT $3 OFFSET $4),count(*) FROM matching`,
		d.scope, match, limit, start).Scan(&ids, &total)
	return ids, total, err
}
