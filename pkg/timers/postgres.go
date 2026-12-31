package timers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/jackc/pgx/v5"
)

type pgStore struct {
	db    *pg.DB
	scope string
	sid   int64
}

var _ Store = (*pgStore)(nil)

// Open verifies that public.player_timers exists and that current_user has
// SELECT, INSERT, and UPDATE privileges (no DELETE), without running DDL.
func Open(ctx context.Context, db *pg.DB, scope string, sid int64) (Store, error) {
	if db == nil || !nonEmptyTrimmed(scope) || sid <= 0 {
		return nil, ErrInvalid
	}
	var (
		tableOID *uint32
		schemaOK bool
		selOK    bool
		insOK    bool
		updOK    bool
		delOK    bool
	)
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.player_timers')::oid`).Scan(&tableOID); err != nil {
		return nil, err
	}
	if tableOID == nil {
		return nil, errors.New("timers: player_timers schema not initialized")
	}
	err := db.QueryRowContext(ctx, `SELECT
 has_schema_privilege(current_user, n.nspname, 'USAGE'),
 has_table_privilege(current_user, c.oid, 'SELECT'),
 has_table_privilege(current_user, c.oid, 'INSERT'),
 has_table_privilege(current_user, c.oid, 'UPDATE'),
 has_table_privilege(current_user, c.oid, 'DELETE')
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.oid = $1::oid`, *tableOID).Scan(&schemaOK, &selOK, &insOK, &updOK, &delOK)
	if err != nil {
		return nil, err
	}
	if !schemaOK || !selOK || !insOK || !updOK || delOK {
		return nil, errors.New("timers: player_timers privileges invalid")
	}
	return &pgStore{db: db, scope: scope, sid: sid}, nil
}

// ScheduleTx idempotently inserts a timer row inside an existing PostgreSQL
// transaction. If a row with the same primary key exists with identical JSON
// payload it returns (false, nil); if the payload differs it returns ErrConflict.
func ScheduleTx(ctx context.Context, tx pgx.Tx, task Task) (bool, error) {
	if tx == nil || !task.Key.Valid() || task.DueAt.IsZero() {
		return false, ErrInvalid
	}
	payload, err := CanonicalPayload(task.Payload)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO public.player_timers
 (scope, sid, uid, kind, task_key, due_at, payload, owner_epoch)
 VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)
 ON CONFLICT (scope, sid, uid, kind, task_key) DO NOTHING`,
		task.Scope, task.SID, task.UID, task.Kind, task.TaskKey,
		task.DueAt.UTC(), []byte(payload), max(task.OwnerEpoch, 0),
	)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var existingPayload []byte
	err = tx.QueryRow(ctx, `SELECT payload FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5`,
		task.Scope, task.SID, task.UID, task.Kind, task.TaskKey).Scan(&existingPayload)
	if err != nil {
		return false, err
	}
	normExisting, err := CanonicalPayload(existingPayload)
	if err != nil {
		return false, ErrConflict
	}
	if !bytes.Equal(normExisting, payload) {
		return false, ErrConflict
	}
	return false, nil
}

func (s *pgStore) Scope() string { return s.scope }
func (s *pgStore) SID() int64    { return s.sid }

const taskCols = `scope, sid, uid, kind, task_key, due_at, payload, state, version, owner_epoch, lease_until, attempts, created_at, updated_at, completed_at`

func scanTask(row pgx.Row) (Task, error) {
	var (
		t     Task
		state string
		raw   []byte
	)
	err := row.Scan(
		&t.Scope, &t.SID, &t.UID, &t.Kind, &t.TaskKey,
		&t.DueAt, &raw, &state, &t.Version, &t.OwnerEpoch,
		&t.LeaseUntil, &t.Attempts, &t.CreatedAt, &t.UpdatedAt, &t.CompletedAt,
	)
	if err != nil {
		return Task{}, err
	}
	t.State = State(state)
	norm, err := CanonicalPayload(raw)
	if err != nil {
		return Task{}, err
	}
	t.Payload = json.RawMessage(norm)
	return t, nil
}

func (s *pgStore) Schedule(ctx context.Context, task Task) (Task, bool, error) {
	if !task.Key.Valid() || task.Scope != s.scope || task.SID != s.sid || task.DueAt.IsZero() {
		return Task{}, false, ErrInvalid
	}
	var (
		out     Task
		created bool
	)
	err := pgx.BeginFunc(ctx, s.db.GetPool(), func(tx pgx.Tx) error {
		var err error
		created, err = ScheduleTx(ctx, tx, task)
		if err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRow(ctx, `SELECT `+taskCols+` FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5`,
			task.Scope, task.SID, task.UID, task.Kind, task.TaskKey))
		return err
	})
	if err != nil {
		return Task{}, false, err
	}
	return out, created, nil
}

func (s *pgStore) Get(ctx context.Context, uid int64, kind, taskKey string) (*Task, error) {
	key := Key{Scope: s.scope, SID: s.sid, UID: uid, Kind: kind, TaskKey: taskKey}
	if !key.Valid() {
		return nil, ErrInvalid
	}
	t, err := scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5`,
		s.scope, s.sid, uid, kind, taskKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *pgStore) NextDueForPlayer(ctx context.Context, uid int64) (*Task, error) {
	if uid <= 0 {
		return nil, ErrInvalid
	}
	t, err := scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND uid=$3 AND state='pending'
 ORDER BY due_at ASC, kind ASC, task_key ASC
 LIMIT 1`, s.scope, s.sid, uid))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *pgStore) ListDueForPlayer(ctx context.Context, uid int64, now time.Time, limit int) ([]Task, error) {
	if uid <= 0 || limit <= 0 {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND uid=$3 AND state='pending' AND due_at <= $4
 ORDER BY due_at ASC, kind ASC, task_key ASC
 LIMIT $5`, s.scope, s.sid, uid, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *pgStore) ClaimDueBatch(ctx context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]Task, error) {
	if leaseDuration <= 0 || limit <= 0 {
		return nil, ErrInvalid
	}
	ts := now.UTC()
	leaseUntil := ts.Add(leaseDuration)
	rows, err := s.db.QueryContext(ctx, `WITH page AS (
 SELECT scope, sid, uid, kind, task_key
 FROM public.player_timers
 WHERE scope=$1 AND sid=$2 AND state='pending' AND due_at <= $3
   AND (lease_until IS NULL OR lease_until <= $3)
 ORDER BY due_at ASC, uid ASC, kind ASC, task_key ASC
 LIMIT $4
 FOR UPDATE SKIP LOCKED
)
UPDATE public.player_timers t
SET lease_until=$5, attempts=t.attempts+1, updated_at=$3
FROM page
WHERE (t.scope, t.sid, t.uid, t.kind, t.task_key) = (page.scope, page.sid, page.uid, page.kind, page.task_key)
RETURNING t.scope, t.sid, t.uid, t.kind, t.task_key, t.due_at, t.payload, t.state, t.version, t.owner_epoch, t.lease_until, t.attempts, t.created_at, t.updated_at, t.completed_at`,
		s.scope, s.sid, ts, limit, leaseUntil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortTasks(out)
	return out, nil
}

func (s *pgStore) classifyMismatch(ctx context.Context, key Key, version, ownerEpoch int64, allowDone bool) error {
	existing, err := s.Get(ctx, key.UID, key.Kind, key.TaskKey)
	if err != nil {
		return err
	}
	if existing.State == StateCancelled {
		return ErrCancelled
	}
	if existing.OwnerEpoch > ownerEpoch {
		return ownership.ErrFenced
	}
	if existing.State == StateDone && !allowDone {
		return ErrConflict
	}
	if existing.Version != version {
		return ErrVersionMismatch
	}
	return ErrConflict
}

func (s *pgStore) RecordEpoch(ctx context.Context, key Key, version, ownerEpoch int64, now time.Time) (int64, error) {
	if !key.Valid() || key.Scope != s.scope || key.SID != s.sid || version <= 0 || ownerEpoch < 0 {
		return 0, ErrInvalid
	}
	var updatedEpoch int64
	err := s.db.QueryRowContext(ctx, `UPDATE public.player_timers
SET owner_epoch = GREATEST(owner_epoch, $7), updated_at = $8
WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5
  AND state='pending' AND version=$6 AND owner_epoch <= $7
RETURNING owner_epoch`,
		key.Scope, key.SID, key.UID, key.Kind, key.TaskKey, version, ownerEpoch, now.UTC()).Scan(&updatedEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, s.classifyMismatch(ctx, key, version, ownerEpoch, false)
	}
	if err != nil {
		return 0, err
	}
	return updatedEpoch, nil
}

func (s *pgStore) Complete(ctx context.Context, key Key, version, ownerEpoch int64, completedAt time.Time) error {
	if !key.Valid() || key.Scope != s.scope || key.SID != s.sid || version <= 0 || ownerEpoch < 0 {
		return ErrInvalid
	}
	ts := completedAt.UTC()
	tag, err := s.db.ExecContext(ctx, `UPDATE public.player_timers
SET state='done', version=version+1, owner_epoch=GREATEST(owner_epoch, $7),
    lease_until=NULL, updated_at=$8, completed_at=$8
WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5
  AND state='pending' AND version=$6 AND owner_epoch <= $7`,
		key.Scope, key.SID, key.UID, key.Kind, key.TaskKey, version, ownerEpoch, ts)
	if err != nil {
		return err
	}
	affected, err := tag.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		return nil
	}
	return s.classifyMismatch(ctx, key, version, ownerEpoch, false)
}

func (s *pgStore) Cancel(ctx context.Context, uid int64, kind, taskKey string, expectedVersion, minEpoch int64, now time.Time) (Task, error) {
	key := Key{Scope: s.scope, SID: s.sid, UID: uid, Kind: kind, TaskKey: taskKey}
	if !key.Valid() || expectedVersion <= 0 || minEpoch < 0 {
		return Task{}, ErrInvalid
	}
	t, err := scanTask(s.db.QueryRowContext(ctx, `UPDATE public.player_timers
SET state='cancelled', lease_until=NULL, version=version+1,
    owner_epoch=GREATEST(owner_epoch, $7), updated_at=$8
WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5
  AND state='pending' AND version=$6 AND ($7 = 0 OR owner_epoch <= $7)
RETURNING `+taskCols,
		key.Scope, key.SID, key.UID, key.Kind, key.TaskKey, expectedVersion, minEpoch, now.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		existing, getErr := s.Get(ctx, uid, kind, taskKey)
		if getErr != nil {
			return Task{}, getErr
		}
		if minEpoch > 0 && existing.OwnerEpoch > minEpoch {
			return Task{}, ownership.ErrFenced
		}
		if existing.State == StateCancelled {
			return existing.Clone(), ErrCancelled
		}
		if existing.State == StateDone {
			return Task{}, ErrConflict
		}
		return Task{}, ErrVersionMismatch
	}
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

func (s *pgStore) Reschedule(ctx context.Context, key Key, version, ownerEpoch int64, nextDue, now time.Time) error {
	if !key.Valid() || key.Scope != s.scope || key.SID != s.sid || version <= 0 || ownerEpoch < 0 || nextDue.IsZero() {
		return ErrInvalid
	}
	tag, err := s.db.ExecContext(ctx, `UPDATE public.player_timers
SET due_at=$8, lease_until=NULL, version=version+1,
    owner_epoch=GREATEST(owner_epoch, $7), updated_at=$9
WHERE scope=$1 AND sid=$2 AND uid=$3 AND kind=$4 AND task_key=$5
  AND state='pending' AND version=$6 AND owner_epoch <= $7`,
		key.Scope, key.SID, key.UID, key.Kind, key.TaskKey, version, ownerEpoch, nextDue.UTC(), now.UTC())
	if err != nil {
		return err
	}
	affected, err := tag.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		return nil
	}
	return s.classifyMismatch(ctx, key, version, ownerEpoch, false)
}
