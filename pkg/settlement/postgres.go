package settlement

import (
	"context"
	"errors"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
)

type postgres struct{ db *pg.DB }

func NewPostgres(ctx context.Context, db *pg.DB) (*Service, error) {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pvp_settlements (
 match_id BIGINT PRIMARY KEY, player_a BIGINT NOT NULL, player_b BIGINT NOT NULL,
 winner BIGINT NOT NULL, points BIGINT NOT NULL, delta_a BIGINT NOT NULL, delta_b BIGINT NOT NULL
 )`)
	if err != nil {
		return nil, err
	}
	return OpenPostgres(db), nil
}

func OpenPostgres(db *pg.DB) *Service { return NewService(postgres{db}) }

func (p postgres) InsertIfAbsent(ctx context.Context, r Result) error {
	_, err := p.db.ExecContext(ctx, `INSERT INTO pvp_settlements
 (match_id, player_a, player_b, winner, points, delta_a, delta_b)
 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (match_id) DO NOTHING`,
		r.MatchID, r.PlayerA, r.PlayerB, r.Winner, r.Points, r.DeltaA, r.DeltaB)
	return err
}

func (p postgres) Get(ctx context.Context, id int64) (Result, error) {
	var r Result
	err := p.db.QueryRowContext(ctx, `SELECT match_id, player_a, player_b, winner, points, delta_a, delta_b
 FROM pvp_settlements WHERE match_id=$1`, id).Scan(&r.MatchID, &r.PlayerA, &r.PlayerB, &r.Winner, &r.Points, &r.DeltaA, &r.DeltaB)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, ErrNotFound
	}
	return r, err
}
