package settlement

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
)

//go:embed schema.sql
var schema string

// Init runs offline on an isolated database, after EnsureOrders.
func Init(ctx context.Context, db *pg.DB, scope string) error {
	if scope == "" {
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, db.GetPool(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, schema); err != nil {
			return err
		}
		var stored string
		err := tx.QueryRow(ctx, `INSERT INTO settlement_scope(singleton,scope)
 SELECT true,$1 WHERE NOT EXISTS(SELECT 1 FROM orders)
 ON CONFLICT DO NOTHING RETURNING scope`, scope).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, "SELECT scope FROM settlement_scope WHERE singleton").Scan(&stored)
		}
		if err != nil {
			return err
		}
		if stored != scope {
			return ErrConflict
		}
		return nil
	})
}

func Open(ctx context.Context, db *pg.DB, scope string, e *Evidence) (*Service, error) {
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT scope FROM settlement_scope WHERE singleton").Scan(&stored); err != nil {
		return nil, err
	}
	if stored == "" || stored != scope {
		return nil, ErrConflict
	}
	return &Service{db, scope, e}, nil
}

func (s *Service) insert(ctx context.Context, t Terms) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pvp_settlements(match_id,terms,evidence_key)
 VALUES ($1,$2,$3) ON CONFLICT(match_id) DO NOTHING`, t.MatchID, t, s.key(t))
	return err
}

const columns = "terms,evidence_key,state,result,digest"

func (s *Service) scan(row pgx.Row, id int64) (Match, error) {
	var m Match
	var raw []byte
	var digest *string
	err := row.Scan(&m.Terms, &m.Key, &m.State, &raw, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return Match{}, ErrNotFound
	}
	if err != nil {
		return Match{}, err
	}
	if !m.Valid() || m.MatchID != id || m.Key != s.key(m.Terms) {
		return Match{}, ErrConflict
	}
	if m.State == Settled {
		if digest == nil || json.Unmarshal(raw, &m.Result) != nil || m.Result == nil {
			return Match{}, ErrConflict
		}
		m.Digest = *digest
		if _, err = m.check(m.Result.Agreement); err != nil {
			return Match{}, err
		}
	}
	return m, nil
}

func (s *Service) Get(ctx context.Context, id int64) (Match, error) {
	if id <= 0 {
		return Match{}, ErrInvalid
	}
	return s.scan(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM pvp_settlements WHERE match_id=$1", id), id)
}

func (s *Service) Cancel(ctx context.Context, id, generation int64) (Match, error) {
	if s.evidence == nil || id <= 0 || generation <= 0 {
		return Match{}, ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pvp_settlements SET state='revoking'
 WHERE match_id=$1 AND (terms->>'generation')::bigint=$2 AND state='pending'`, id, generation)
	if err != nil {
		return Match{}, errors.Join(ErrPending, err)
	}
	m, err := s.Get(ctx, id)
	if err == nil && m.Generation != generation {
		return Match{}, ErrConflict
	}
	if err != nil || m.State != Revoking {
		return m, err
	}
	if err = s.finishRevoke(ctx, m); err != nil {
		return Match{}, err
	}
	return s.Get(ctx, id)
}

func (s *Service) finishRevoke(ctx context.Context, m Match) error {
	if err := s.evidence.revoke(ctx, m); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pvp_settlements SET state='cancelled'
 WHERE match_id=$1 AND state='revoking'`, m.MatchID)
	return err
}

func (s *Service) finalize(ctx context.Context, r Result) error {
	return pgx.BeginFunc(ctx, s.db.GetPool(), func(tx pgx.Tx) error {
		m, err := s.scan(tx.QueryRow(ctx, "SELECT "+columns+" FROM pvp_settlements WHERE match_id=$1 FOR UPDATE", r.MatchID), r.MatchID)
		if err != nil {
			return err
		}
		expected, err := m.check(r.Agreement)
		if err != nil {
			return err
		}
		if expected != r {
			return ErrConflict
		}
		if m.State == Settled {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE pvp_settlements SET state='settled',result=$2,digest=$3 WHERE match_id=$1`, r.MatchID, r, m.digest(r.Winner))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO settlement_outbox(source,business_id,uid,points)
 VALUES ('pvp',$1,$2,$3),('pvp',$1,$4,$5)`, m.Key, r.PlayerA, r.DeltaA, r.PlayerB, r.DeltaB)
		return err
	})
}
