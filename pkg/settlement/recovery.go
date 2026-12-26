package settlement

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type Batch struct {
	Examined  int `json:"examined"`
	Delivered int `json:"delivered"`
}

// Rotate a bounded page before doing remote I/O. A crash leaves the rows
// eligible and a missing or broken first match cannot starve later pages.
func (s *Service) pending(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `WITH page AS (
 SELECT match_id FROM pvp_settlements WHERE state IN ('pending','revoking')
 ORDER BY checked_at,match_id LIMIT 16 FOR UPDATE SKIP LOCKED)
 UPDATE pvp_settlements m SET checked_at=clock_timestamp() FROM page
 WHERE m.match_id=page.match_id RETURNING m.match_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

func (s *Service) recoverMatch(ctx context.Context, id int64) error {
	m, err := s.Get(ctx, id)
	if err == nil && m.State == Revoking {
		return s.finishRevoke(ctx, m)
	}
	if err != nil || m.State != Pending {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	r, err := s.evidence.read(check, m)
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrPending):
		_, err = s.db.ExecContext(ctx, `UPDATE pvp_settlements SET state='arbitration'
 WHERE match_id=$1 AND state='pending' AND created_at<=now()-interval '24 hours'`, id)
		return err
	case errors.Is(err, ErrCancelled):
		return nil
	case err != nil:
		return err
	}
	// On an ambiguous commit the next scan observes either a pending match
	// or its committed outbox. Do not start a detached foreground read here.
	err = s.finalize(ctx, r)
	if errors.Is(err, ErrPending) || errors.Is(err, ErrCancelled) || errors.Is(err, ErrArbitration) {
		return nil
	}
	return err
}

// All keys in the bounded page get a turn. Mongo waits share one deadline
// and leave at least half of the remaining round for PostgreSQL delivery.
func (s *Service) recoverPage(ctx context.Context) (int, error) {
	budget := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	page, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ids, err := s.pending(page)
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(ids))
	for i, id := range ids {
		wg.Go(func() { errs[i] = s.recoverMatch(page, id) })
	}
	wg.Wait()
	return len(ids), errors.Join(errs...)
}

func (s *Service) Recover(ctx context.Context) (Batch, error) {
	if s.evidence == nil {
		return Batch{}, ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, `WITH page AS (
 SELECT store,trans_id FROM payment_intents WHERE state='pending' AND created_at<=now()-interval '24 hours'
 ORDER BY created_at LIMIT 128 FOR UPDATE SKIP LOCKED)
 UPDATE payment_intents p SET state='arbitration' FROM page
 WHERE p.store=page.store AND p.trans_id=page.trans_id`)
	examined, scanErr := s.recoverPage(ctx)
	delivered, deliverErr := s.deliver(ctx)
	return Batch{Examined: examined, Delivered: delivered}, errors.Join(err, scanErr, deliverErr)
}

type delivery struct {
	Source     string
	BusinessID string
	UID        int64
}

func (s *Service) deliver(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `WITH page AS (
 SELECT source,business_id,uid FROM settlement_outbox WHERE NOT delivered
 ORDER BY checked_at LIMIT 128 FOR UPDATE SKIP LOCKED)
 UPDATE settlement_outbox o SET checked_at=clock_timestamp() FROM page
 WHERE (o.source,o.business_id,o.uid)=(page.source,page.business_id,page.uid)
 RETURNING o.source,o.business_id,o.uid`)
	if err != nil {
		return 0, err
	}
	jobs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[delivery])
	if err != nil {
		return 0, err
	}
	var n int
	for _, job := range jobs {
		if ctx.Err() != nil {
			return n, errors.Join(err, ctx.Err())
		}
		if e := s.project(ctx, job); e != nil {
			err = errors.Join(err, e)
			continue
		}
		n++
	}
	return n, err
}

// The projection consumes only newly inserted receipts. A crash after this
// statement and before the independent acknowledgement is safe to replay.
func (s *Service) project(ctx context.Context, d delivery) error {
	_, err := s.db.ExecContext(ctx, `WITH fresh AS (
 INSERT INTO settlement_receipts(source,business_id,uid,points,entitlement)
 SELECT source,business_id,uid,points,entitlement FROM settlement_outbox
 WHERE source=$1 AND business_id=$2 AND uid=$3
 ON CONFLICT DO NOTHING RETURNING uid,points,entitlement)
 INSERT INTO settlement_projection AS p(uid,points,cents)
 SELECT uid,points,coalesce((entitlement->>'cents')::numeric,0) FROM fresh
 ON CONFLICT(uid) DO UPDATE SET points=p.points+excluded.points,cents=p.cents+excluded.cents`,
		d.Source, d.BusinessID, d.UID)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE settlement_outbox SET delivered=true
 WHERE source=$1 AND business_id=$2 AND uid=$3`, d.Source, d.BusinessID, d.UID)
	return err
}
