package timers

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
)

// MemoryStore is an in-memory Store implementing the exact soft-state,
// idempotency, leasing, CAS version, and owner_epoch fencing semantics of the
// PostgreSQL store for deterministic unit and synctest verification.
type MemoryStore struct {
	mu    sync.Mutex
	scope string
	sid   int64
	rows  map[Key]Task
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore constructs an isolated in-memory timer store for (scope, sid).
func NewMemoryStore(scope string, sid int64) *MemoryStore {
	if !nonEmptyTrimmed(scope) || sid <= 0 {
		panic("timers: invalid memory store scope or sid")
	}
	return &MemoryStore{
		scope: scope,
		sid:   sid,
		rows:  make(map[Key]Task),
	}
}

func (m *MemoryStore) Scope() string { return m.scope }
func (m *MemoryStore) SID() int64    { return m.sid }

func (m *MemoryStore) Schedule(_ context.Context, task Task) (Task, bool, error) {
	if !task.Key.Valid() || task.Scope != m.scope || task.SID != m.sid || task.DueAt.IsZero() {
		return Task{}, false, ErrInvalid
	}
	payload, err := CanonicalPayload(task.Payload)
	if err != nil {
		return Task{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.rows[task.Key]; ok {
		if !bytes.Equal(existing.Payload, payload) {
			return Task{}, false, ErrConflict
		}
		return existing.Clone(), false, nil
	}
	now := time.Now().UTC()
	stored := Task{
		Key:        task.Key,
		DueAt:      task.DueAt.UTC(),
		Payload:    append(json.RawMessage(nil), payload...),
		State:      StatePending,
		Version:    1,
		OwnerEpoch: max(task.OwnerEpoch, 0),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	m.rows[task.Key] = stored
	return stored.Clone(), true, nil
}

func (m *MemoryStore) Get(_ context.Context, uid int64, kind, taskKey string) (*Task, error) {
	key := Key{Scope: m.scope, SID: m.sid, UID: uid, Kind: kind, TaskKey: taskKey}
	if !key.Valid() {
		return nil, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	if !ok {
		return nil, ErrNotFound
	}
	cp := row.Clone()
	return &cp, nil
}

func (m *MemoryStore) NextDueForPlayer(_ context.Context, uid int64) (*Task, error) {
	if uid <= 0 {
		return nil, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *Task
	for _, row := range m.rows {
		if row.UID != uid || row.State != StatePending {
			continue
		}
		if best == nil || taskBefore(row, *best) {
			cp := row.Clone()
			best = &cp
		}
	}
	return best, nil
}

func (m *MemoryStore) ListDueForPlayer(_ context.Context, uid int64, now time.Time, limit int) ([]Task, error) {
	if uid <= 0 || limit <= 0 {
		return nil, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Task
	for _, row := range m.rows {
		if row.UID != uid || row.State != StatePending || row.DueAt.After(now) {
			continue
		}
		out = append(out, row.Clone())
	}
	sortTasks(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) ClaimDueBatch(_ context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]Task, error) {
	if leaseDuration <= 0 || limit <= 0 {
		return nil, ErrInvalid
	}
	now = now.UTC()
	leaseUntil := now.Add(leaseDuration)
	m.mu.Lock()
	defer m.mu.Unlock()
	var candidates []Task
	for _, row := range m.rows {
		if row.State != StatePending || row.DueAt.After(now) {
			continue
		}
		if row.LeaseUntil != nil && row.LeaseUntil.After(now) {
			continue
		}
		candidates = append(candidates, row)
	}
	sortTasks(candidates)
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]Task, 0, len(candidates))
	for _, c := range candidates {
		row := m.rows[c.Key]
		lu := leaseUntil
		row.LeaseUntil = &lu
		row.Attempts++
		row.UpdatedAt = now
		m.rows[c.Key] = row
		out = append(out, row.Clone())
	}
	return out, nil
}

func (m *MemoryStore) RecordEpoch(_ context.Context, key Key, version, ownerEpoch int64, now time.Time) (int64, error) {
	if !key.Valid() || key.Scope != m.scope || key.SID != m.sid || version <= 0 || ownerEpoch < 0 {
		return 0, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	if !ok {
		return 0, ErrNotFound
	}
	if row.State == StateCancelled {
		return 0, ErrCancelled
	}
	if row.State != StatePending {
		return 0, ErrConflict
	}
	if row.Version != version {
		return 0, ErrVersionMismatch
	}
	if row.OwnerEpoch > ownerEpoch {
		return 0, ownership.ErrFenced
	}
	if ownerEpoch > row.OwnerEpoch {
		row.OwnerEpoch = ownerEpoch
		row.UpdatedAt = now.UTC()
		m.rows[key] = row
	}
	return row.OwnerEpoch, nil
}

func (m *MemoryStore) Complete(_ context.Context, key Key, version, ownerEpoch int64, completedAt time.Time) error {
	if !key.Valid() || key.Scope != m.scope || key.SID != m.sid || version <= 0 || ownerEpoch < 0 {
		return ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	if !ok {
		return ErrNotFound
	}
	if row.State == StateCancelled {
		return ErrCancelled
	}
	if row.OwnerEpoch > ownerEpoch {
		return ownership.ErrFenced
	}
	if row.State == StateDone {
		return ErrConflict
	}
	if row.Version != version {
		return ErrVersionMismatch
	}
	ts := completedAt.UTC()
	row.State = StateDone
	row.Version++
	if ownerEpoch > row.OwnerEpoch {
		row.OwnerEpoch = ownerEpoch
	}
	row.LeaseUntil = nil
	row.UpdatedAt = ts
	row.CompletedAt = &ts
	m.rows[key] = row
	return nil
}

func (m *MemoryStore) Cancel(_ context.Context, uid int64, kind, taskKey string, expectedVersion, minEpoch int64, now time.Time) (Task, error) {
	key := Key{Scope: m.scope, SID: m.sid, UID: uid, Kind: kind, TaskKey: taskKey}
	if !key.Valid() || expectedVersion <= 0 || minEpoch < 0 {
		return Task{}, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	if !ok {
		return Task{}, ErrNotFound
	}
	if row.OwnerEpoch > minEpoch && minEpoch > 0 {
		return Task{}, ownership.ErrFenced
	}
	if row.State == StateDone {
		return Task{}, ErrConflict
	}
	if row.State == StateCancelled {
		return row.Clone(), ErrCancelled
	}
	if row.Version != expectedVersion {
		return Task{}, ErrVersionMismatch
	}
	row.State = StateCancelled
	row.LeaseUntil = nil
	row.Version++
	if minEpoch > row.OwnerEpoch {
		row.OwnerEpoch = minEpoch
	}
	row.UpdatedAt = now.UTC()
	m.rows[key] = row
	return row.Clone(), nil
}

func (m *MemoryStore) Reschedule(_ context.Context, key Key, version, ownerEpoch int64, nextDue, now time.Time) error {
	if !key.Valid() || key.Scope != m.scope || key.SID != m.sid || version <= 0 || ownerEpoch < 0 || nextDue.IsZero() {
		return ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	if !ok {
		return ErrNotFound
	}
	if row.State == StateCancelled {
		return ErrCancelled
	}
	if row.OwnerEpoch > ownerEpoch {
		return ownership.ErrFenced
	}
	if row.State != StatePending {
		return ErrConflict
	}
	if row.Version != version {
		return ErrVersionMismatch
	}
	row.DueAt = nextDue.UTC()
	row.LeaseUntil = nil
	row.Version++
	if ownerEpoch > row.OwnerEpoch {
		row.OwnerEpoch = ownerEpoch
	}
	row.UpdatedAt = now.UTC()
	m.rows[key] = row
	return nil
}

// Count returns total stored rows (including soft-state done/cancelled rows).
func (m *MemoryStore) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

func taskBefore(a, b Task) bool {
	if !a.DueAt.Equal(b.DueAt) {
		return a.DueAt.Before(b.DueAt)
	}
	if a.UID != b.UID {
		return a.UID < b.UID
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.TaskKey < b.TaskKey
}

func sortTasks(tasks []Task) {
	for i := 1; i < len(tasks); i++ {
		cur := tasks[i]
		j := i - 1
		for j >= 0 && taskBefore(cur, tasks[j]) {
			tasks[j+1] = tasks[j]
			j--
		}
		tasks[j+1] = cur
	}
}
