// Package prepare creates a visitor plan's rooms once, before any reader
// partition starts. Only the independent witness can confirm a fixture.
package prepare

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

// Receipt describes an independent majority read and directory check.
// SoleOwner requires one member joined at creation, with no requests or invites.
type Receipt struct {
	RoomID                       int64 `json:"-"`
	OwnerUID                     int64 `json:"-"`
	RoomType, CreatedAt, Version int64
	Open, SoleOwner, Directory   bool
}

// Witness must check the registered owner, room and writer against the
// isolated stores. Use the supplied context for bounded I/O. Return the
// observed state, never an echo of the request. An empty receipt is
// unconfirmed. Keep identities in memory.
type Witness func(ctx context.Context, room workload.Room, ownerUID int64) (Receipt, error)

// Failure identifies the first incomplete step. OwnerUID is for read-only
// reconciliation when available, never a logical slot or a metric label.
type Failure struct {
	Stage    string
	OwnerUID int64 `json:"-"`
	cause    error
}

func (e *Failure) Error() string { return "room preparation failed at " + e.Stage }
func (e *Failure) Unwrap() error { return e.cause }

func failure(stage string, uid int64, err error) error {
	// Do not retain transport or witness error text in the error chain.
	for _, known := range []error{
		client.ErrMismatch, client.ErrRoomCommandWindowFull, client.ErrRoomReadWindowFull,
		client.ErrRoomReadBusy, client.ErrRejected, context.Canceled, context.DeadlineExceeded, client.ErrTransport,
	} {
		if errors.Is(err, known) {
			return &Failure{Stage: stage, OwnerUID: uid, cause: known}
		}
	}
	return &Failure{Stage: stage, OwnerUID: uid, cause: client.ErrOutcomeUnknown}
}

type opener func(context.Context, string) (int64, session, error)

// Batch owns the complete, unpartitioned setup phase for one fresh environment.
type Batch struct {
	rooms  []workload.Room
	open   opener
	used   atomic.Bool
	active *atomic.Bool
}

var ownerPhase atomic.Bool

// New uses the same local exercise settings as the formal control room.
// Run one setup process for the entire plan, even with two load generators.
func New(plan *workload.Plan, keys *client.Credentials) (*Batch, error) {
	if keys == nil {
		return nil, errors.New("missing client credentials")
	}
	return newBatch(plan, &ownerPhase, func(ctx context.Context, name string) (int64, session, error) {
		a, err := client.RegisterNamed(ctx, "local", name)
		if err != nil {
			return 0, nil, err
		}
		if err = ctx.Err(); err != nil {
			return a.UID(), nil, err
		}
		s, err := client.ConnectTo(ctx, "gate-a", "tcp", a, keys, 1)
		if err != nil {
			return a.UID(), nil, err
		}
		return a.UID(), s, nil
	})
}

func newBatch(plan *workload.Plan, active *atomic.Bool, open opener) (*Batch, error) {
	if plan == nil || open == nil {
		return nil, errors.New("missing preparation inputs")
	}
	readers, err := plan.Part(0, 1)
	if err != nil {
		return nil, err
	}
	rooms := plan.Rooms()
	names := make(map[string]bool, len(rooms))
	for _, r := range rooms {
		if names[r.Owner] {
			return nil, errors.New("duplicate owner")
		}
		names[r.Owner] = true
	}
	for _, r := range readers {
		if names[r.Account] {
			return nil, errors.New("owner overlaps visitor")
		}
	}
	return &Batch{rooms: rooms, open: open, active: active}, nil
}

// Run returns the independently confirmed prefix of Plan.Rooms in plan order.
// Only on success may the caller use these fixtures and start reader logins.
// On error stop the round and reconcile. The prefix is not a retry cursor.
func (b *Batch) Run(ctx context.Context, witness Witness) ([]Receipt, error) {
	if b == nil || b.open == nil || witness == nil {
		return nil, errors.New("missing preparation or witness")
	}
	if !b.used.CompareAndSwap(false, true) {
		return nil, errors.New("preparation already attempted")
	}
	if !b.active.CompareAndSwap(false, true) {
		return nil, errors.New("owner phase already active")
	}
	defer b.active.Store(false)

	seen := make(map[int64]bool, len(b.rooms))
	confirmed := make([]Receipt, 0, len(b.rooms))
	start := time.Now()
	for _, r := range b.rooms {
		if err := waitUntil(ctx, start.Add(r.LoginAt)); err != nil {
			return confirmed, failure("schedule", 0, err)
		}
		want, err := b.create(ctx, r, seen)
		if err != nil {
			return confirmed, err
		}
		// Use actual progress as well as the logical schedule. Never catch up
		// after a slow login, even across the transition to the first visitor.
		next := time.Now().Add(workload.LoginInterval)
		if err = confirm(ctx, witness, r, want); err != nil {
			return confirmed, failure("witness", want.OwnerUID, err)
		}
		confirmed = append(confirmed, want)
		if err = waitUntil(ctx, next); err != nil {
			return confirmed, failure("schedule", 0, err)
		}
	}
	return confirmed, nil
}

func waitUntil(ctx context.Context, at time.Time) error {
	if d := time.Until(at); d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func confirm(ctx context.Context, witness Witness, r workload.Room, want Receipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	got, err := witness(ctx, r, want.OwnerUID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if got == (Receipt{}) {
		return client.ErrOutcomeUnknown
	}
	if got != want {
		return client.ErrMismatch
	}
	return nil
}
