// Package timers provides PostgreSQL-backed persistent player timers with
// soft-state cancellation, idempotent scheduling, owner-epoch fencing, online
// next-due timers, and offline SKIP LOCKED entity wakeup.
package timers

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// State describes the soft-state lifecycle of a persistent timer row.
type State string

const (
	StatePending   State = "pending"
	StateDone      State = "done"
	StateCancelled State = "cancelled"
)

// KindPaymentDeliveryWakeup wakes an offline player to drain newly settled
// payment deliveries without backfilling historical orders.
const KindPaymentDeliveryWakeup = "payment_delivery_wakeup"

var (
	ErrInvalid         = errors.New("timers: invalid input")
	ErrNotFound        = errors.New("timers: task not found")
	ErrConflict        = errors.New("timers: task conflict")
	ErrCancelled       = errors.New("timers: task cancelled")
	ErrVersionMismatch = errors.New("timers: version mismatch")
)

// Key uniquely identifies a timer task within a scope and logical server ID.
type Key struct {
	Scope   string
	SID     int64
	UID     int64
	Kind    string
	TaskKey string
}

func nonEmptyTrimmed(s string) bool {
	return s != "" && strings.TrimSpace(s) == s
}

// Valid reports whether every key component is non-empty and properly bounded.
func (k Key) Valid() bool {
	return nonEmptyTrimmed(k.Scope) &&
		k.SID > 0 &&
		k.UID > 0 &&
		nonEmptyTrimmed(k.Kind) &&
		nonEmptyTrimmed(k.TaskKey)
}

// Task represents one persistent timer row.
type Task struct {
	Key
	DueAt       time.Time
	Payload     json.RawMessage
	State       State
	Version     int64
	OwnerEpoch  int64
	LeaseUntil  *time.Time
	Attempts    int32
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt *time.Time
}

// Clone returns a deep copy of t so callers cannot alias mutable slices/pointers.
func (t Task) Clone() Task {
	cp := t
	if t.Payload != nil {
		cp.Payload = append(json.RawMessage(nil), t.Payload...)
	}
	if t.LeaseUntil != nil {
		v := *t.LeaseUntil
		cp.LeaseUntil = &v
	}
	if t.CompletedAt != nil {
		v := *t.CompletedAt
		cp.CompletedAt = &v
	}
	return cp
}

// CanonicalPayload normalizes raw JSON payload bytes. Empty input defaults to "{}".
// Non-object JSON or trailing tokens are rejected with ErrInvalid.
func CanonicalPayload(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, ErrInvalid
	}
	if dec.More() {
		return nil, ErrInvalid
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, ErrInvalid
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, ErrInvalid
	}
	return json.RawMessage(out), nil
}
