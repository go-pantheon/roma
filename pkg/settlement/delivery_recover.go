package settlement

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/jackc/pgx/v5"
)

// DeliveryRecoverAction defines the allowed controlled admin state transitions
// on payment_deliveries rows. None of these actions ever forge an Ack or
// backfill historical orders.
type DeliveryRecoverAction string

const (
	RecoverActionBlock      DeliveryRecoverAction = "block"
	RecoverActionQuarantine DeliveryRecoverAction = "quarantine"
	RecoverActionRelease    DeliveryRecoverAction = "release"
)

// DeliveryRecoverRequest specifies a version-checked administrative transition
// for one existing payment_deliveries row.
type DeliveryRecoverRequest struct {
	UID             int64
	Store           string
	TransID         string
	Action          DeliveryRecoverAction
	ExpectedVersion int64
	Reason          string
	ScheduleWakeup  bool
}

// Valid reports whether the request specifies a complete, bounded transition.
func (r DeliveryRecoverRequest) Valid() bool {
	if r.UID <= 0 || !nonEmptyTrimmed(r.Store) || strings.TrimSpace(r.TransID) == "" || r.ExpectedVersion <= 0 {
		return false
	}
	switch r.Action {
	case RecoverActionBlock, RecoverActionQuarantine:
		return ValidBlockReason(r.Reason) && !r.ScheduleWakeup
	case RecoverActionRelease:
		return r.Reason == ""
	default:
		return false
	}
}

// DeliveryRecoverResult is the sanitized output returned after a committed
// administrative delivery transition.
type DeliveryRecoverResult struct {
	Seq             int64  `json:"seq"`
	PreviousState   string `json:"previous_state"`
	State           string `json:"state"`
	StateVersion    int64  `json:"state_version"`
	BlockReason     string `json:"block_reason,omitempty"`
	WakeupScheduled bool   `json:"wakeup_scheduled"`
}

// RecoverDelivery executes a single version-guarded soft-state transition on an
// existing payment_deliveries row inside a PostgreSQL transaction.
//
// Rules enforced under FOR UPDATE:
//   - settlement_scope must match scope.
//   - Row must exist, belong to req.UID, and match req.ExpectedVersion.
//   - delivered rows are immutable and always rejected with ErrConflict.
//   - block: pending -> blocked (requires bounded reason).
//   - quarantine: pending|blocked -> quarantined (requires bounded reason).
//   - release: blocked|quarantined -> pending ONLY after a non-nil catalog
//     read-only check confirms FrozenOK and PrizeStatus == ok; optionally
//     enqueues a fresh payment_delivery_wakeup timer in the same transaction.
func RecoverDelivery( //nolint:gocognit // transactional state-version guarded recovery state machine
	ctx context.Context,
	db *pg.DB,
	scope string,
	req DeliveryRecoverRequest,
	itemMax ItemMaxLookup,
) (DeliveryRecoverResult, error) {
	if db == nil || !nonEmptyTrimmed(scope) || !req.Valid() {
		return DeliveryRecoverResult{}, ErrInvalid
	}

	var result DeliveryRecoverResult
	err := pgx.BeginFunc(ctx, db.GetPool(), func(tx pgx.Tx) error {
		var storedScope string
		if err := tx.QueryRow(ctx, "SELECT scope FROM settlement_scope WHERE singleton").Scan(&storedScope); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrConflict
			}
			return err
		}
		if storedScope != scope {
			return ErrConflict
		}

		row, err := queryDeliveryRowTx(ctx, tx, `SELECT
 seq, scope, store, trans_id, uid, product, cents, prize, digest, state, state_version, block_reason, blocked_since,
 delivered_at IS NOT NULL, proof_version, proof_epoch, proof_boot_id, proof_activation_id
FROM payment_deliveries
WHERE scope=$1 AND store=$2 AND trans_id=$3
FOR UPDATE`, scope, req.Store, req.TransID)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		if row.UID != req.UID || row.StateVersion != req.ExpectedVersion {
			return ErrConflict
		}
		if row.State == deliveryDone {
			return ErrConflict
		}

		nextVersion := row.StateVersion + 1
		var (
			nextState   string
			blockReason *string
			wakeup      bool
		)

		switch req.Action {
		case RecoverActionBlock:
			if row.State != deliveryPending {
				return ErrConflict
			}
			nextState = deliveryBlocked
			r := req.Reason
			blockReason = &r
			if _, err := tx.Exec(ctx, `UPDATE payment_deliveries
SET state=$4, block_reason=$5, blocked_since=now(), state_version=$6
WHERE scope=$1 AND store=$2 AND trans_id=$3 AND uid=$7 AND state_version=$8 AND state='pending'`,
				scope, req.Store, req.TransID, nextState, r, nextVersion, req.UID, req.ExpectedVersion); err != nil {
				return err
			}
		case RecoverActionQuarantine:
			if row.State != deliveryPending && row.State != deliveryBlocked {
				return ErrConflict
			}
			nextState = deliveryQuarantined
			r := req.Reason
			blockReason = &r
			if _, err := tx.Exec(ctx, `UPDATE payment_deliveries
SET state=$4, block_reason=$5, blocked_since=COALESCE(blocked_since, now()), state_version=$6
WHERE scope=$1 AND store=$2 AND trans_id=$3 AND uid=$7 AND state_version=$8 AND state IN ('pending','blocked')`,
				scope, req.Store, req.TransID, nextState, r, nextVersion, req.UID, req.ExpectedVersion); err != nil {
				return err
			}
		case RecoverActionRelease:
			if row.State != deliveryBlocked && row.State != deliveryQuarantined {
				return ErrConflict
			}
			preRow := *row
			preRow.State = deliveryPending
			preRow.BlockReason = nil
			preRow.BlockedSince = nil
			preDiag := diagnoseDeliveryRow(req.UID, scope, preRow, nil, itemMax)
			if itemMax == nil || !preDiag.FrozenOK || preDiag.PrizeStatus != PrizeDiagOK {
				return ErrConflict
			}
			nextState = deliveryPending
			if _, err := tx.Exec(ctx, `UPDATE payment_deliveries
SET state='pending', block_reason=NULL, blocked_since=NULL, state_version=$4
WHERE scope=$1 AND store=$2 AND trans_id=$3 AND uid=$5 AND state_version=$6 AND state IN ('blocked','quarantined')`,
				scope, req.Store, req.TransID, nextVersion, req.UID, req.ExpectedVersion); err != nil {
				return err
			}
			if req.ScheduleWakeup {
				if _, err := timers.ScheduleTx(ctx, tx, timers.Task{
					Key: timers.Key{
						Scope:   scope,
						SID:     startup.DefaultServerID,
						UID:     req.UID,
						Kind:    timers.KindPaymentDeliveryWakeup,
						TaskKey: fmt.Sprintf("%s:%s:v%d", req.Store, req.TransID, nextVersion),
					},
					DueAt: time.Now().UTC(),
				}); err != nil {
					return err
				}
				wakeup = true
			}
		default:
			return ErrInvalid
		}

		result = DeliveryRecoverResult{
			Seq:             row.Seq,
			PreviousState:   row.State,
			State:           nextState,
			StateVersion:    nextVersion,
			WakeupScheduled: wakeup,
		}
		if blockReason != nil {
			result.BlockReason = *blockReason
		}
		return nil
	})
	if err != nil {
		return DeliveryRecoverResult{}, err
	}
	return result, nil
}
