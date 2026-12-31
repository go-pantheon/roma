package timers

import (
	"context"
	"time"
)

// Store abstracts persistent player timer storage using soft-state transitions
// (no DELETE operations), optimistic version checks, and owner_epoch fencing.
type Store interface {
	Scope() string
	SID() int64

	// Schedule inserts task idempotently on (scope, sid, uid, kind, task_key).
	// If an identical payload already exists, it returns (existing, false, nil).
	// If the key exists with a different payload, it returns ErrConflict.
	Schedule(ctx context.Context, task Task) (Task, bool, error)

	// Get returns the task identified by (scope, sid, uid, kind, taskKey), or
	// ErrNotFound when absent.
	Get(ctx context.Context, uid int64, kind, taskKey string) (*Task, error)

	// NextDueForPlayer returns the earliest pending task for uid, or (nil, nil).
	NextDueForPlayer(ctx context.Context, uid int64) (*Task, error)

	// ListDueForPlayer returns up to limit pending tasks for uid due at or before now.
	ListDueForPlayer(ctx context.Context, uid int64, now time.Time, limit int) ([]Task, error)

	// ClaimDueBatch atomically leases up to limit due pending tasks using
	// FOR UPDATE SKIP LOCKED semantics and increments attempts.
	ClaimDueBatch(ctx context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]Task, error)

	// RecordEpoch advances owner_epoch monotonically for a pending task and
	// rejects lower epochs with ownership.ErrFenced.
	RecordEpoch(ctx context.Context, key Key, version, ownerEpoch int64, now time.Time) (int64, error)

	// Complete transitions a pending task to done with soft-state completed_at.
	// Lower ownerEpoch returns ownership.ErrFenced; mismatched version returns
	// ErrVersionMismatch; cancelled tasks return ErrCancelled.
	Complete(ctx context.Context, key Key, version, ownerEpoch int64, completedAt time.Time) error

	// Cancel performs a conditional soft-state cancellation on a pending or
	// leased task without deleting the row. When minEpoch > 0, rows fenced by
	// a higher owner_epoch return ownership.ErrFenced.
	Cancel(ctx context.Context, uid int64, kind, taskKey string, expectedVersion, minEpoch int64, now time.Time) (Task, error)

	// Reschedule advances a pending task's due_at, clears its lease, and bumps
	// version while enforcing owner_epoch fencing.
	Reschedule(ctx context.Context, key Key, version, ownerEpoch int64, nextDue, now time.Time) error
}
