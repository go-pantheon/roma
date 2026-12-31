package settlement

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
)

const (
	DeliveryDiagNotFound              = "not_found"
	DeliveryDiagPending               = "pending"
	DeliveryDiagPendingCatalogUnknown = "pending_catalog_unknown"
	DeliveryDiagBlocked               = "blocked"
	DeliveryDiagQuarantined           = "quarantined"
	DeliveryDiagBlockedPrize          = "blocked_prize"
	DeliveryDiagBlockedBehindHead     = "blocked_behind_head"
	DeliveryDiagCorruptRow            = "corrupt_row"
	DeliveryDiagDelivered             = "delivered"
	DeliveryDiagProofConflict         = "proof_conflict"

	PrizeDiagOK             = "ok"
	PrizeDiagCatalogUnknown = "catalog_unknown"
	PrizeDiagInvalidBasic   = "invalid_basic"
	PrizeDiagUnknownItem    = "unknown_item"
	PrizeDiagExceedsItemMax = "exceeds_item_max"
	PrizeDiagCorruptJSON    = "corrupt_json"
)

// ItemMaxLookup resolves the effective single-item stack cap for itemID from
// the loaded game catalog. A nil lookup means catalog verification is unavailable.
type ItemMaxLookup func(itemID int64) (maxAmount uint64, ok bool)

// DeliveryStatusQuery selects the read-only delivery diagnosis scope for one
// player UID, optionally paired with a specific (Store, TransID) order.
type DeliveryStatusQuery struct {
	UID     int64
	Store   string
	TransID string
}

// Valid reports whether the query specifies a positive UID and either no order
// key or a complete (Store, TransID) pair.
func (q DeliveryStatusQuery) Valid() bool {
	if q.UID <= 0 {
		return false
	}
	if q.Store == "" && q.TransID == "" {
		return true
	}
	return nonEmptyTrimmed(q.Store) && strings.TrimSpace(q.TransID) != ""
}

// DeliveryRowSnapshot holds one raw payment_deliveries row for read-only diagnosis.
type DeliveryRowSnapshot struct {
	Seq               int64
	Scope             string
	Store             string
	TransID           string
	UID               int64
	Product           int64
	Cents             int64
	PrizeRaw          []byte
	Digest            string
	State             string
	StateVersion      int64
	BlockReason       *string
	BlockedSince      *time.Time
	DeliveredAtSet    bool
	ProofVersion      *int64
	ProofEpoch        *int64
	ProofBootID       *string
	ProofActivationID *string
}

// SnapshotDeliveryRow constructs an authentic DeliveryRowSnapshot from an
// in-memory Delivery and optional DeliveryProof using the production digest and
// prize encoding (for read-only no-PG demonstrations and unit tests).
func SnapshotDeliveryRow(order Delivery, delivered bool, proof *DeliveryProof) DeliveryRowSnapshot {
	state := deliveryPending
	if delivered {
		state = deliveryDone
	}
	snap := DeliveryRowSnapshot{
		Seq:          order.Seq,
		Scope:        order.Scope,
		Store:        order.Store,
		TransID:      order.TransID,
		UID:          order.UID,
		Product:      order.Product,
		Cents:        order.Cents,
		PrizeRaw:     encodeRawPrize(order.Prize),
		Digest:       deliveryDigest(order),
		State:        state,
		StateVersion: 1,
	}
	if proof != nil {
		v := proof.Version
		e := proof.Epoch
		b := proof.BootID
		a := proof.ActivationID
		snap.DeliveredAtSet = delivered
		snap.ProofVersion = &v
		snap.ProofEpoch = &e
		snap.ProofBootID = &b
		snap.ProofActivationID = &a
	}
	return snap
}

// DeliveryRecordDiagnosis reports the sanitized diagnosis of one queue head or
// targeted order without exposing raw transaction IDs, scopes, or node tokens.
type DeliveryRecordDiagnosis struct {
	Found         bool       `json:"found"`
	Seq           *int64     `json:"seq,omitempty"`
	State         string     `json:"state,omitempty"`
	StateVersion  int64      `json:"state_version,omitempty"`
	BlockReason   string     `json:"block_reason,omitempty"`
	BlockedSince  *time.Time `json:"blocked_since,omitempty"`
	Status        string     `json:"status"`
	Blocked       bool       `json:"blocked"`
	BlockedByHead bool       `json:"blocked_by_head,omitempty"`
	HeadSeq       *int64     `json:"head_seq,omitempty"`
	FrozenOK      bool       `json:"frozen_ok"`
	PrizeStatus   string     `json:"prize_status,omitempty"`
	ProofValid    bool       `json:"proof_valid"`
	ProofVersion  int64      `json:"proof_version,omitempty"`
	ProofEpoch    int64      `json:"proof_epoch,omitempty"`
}

// DeliveryStatusReport is the sanitized JSON output of read-only delivery
// diagnosis. It never infers live player bag capacity or MongoDB state.
type DeliveryStatusReport struct {
	UID            int64                    `json:"uid"`
	CatalogChecked bool                     `json:"catalog_checked"`
	PendingCount   int64                    `json:"pending_count"`
	Head           *DeliveryRecordDiagnosis `json:"head,omitempty"`
	Order          *DeliveryRecordDiagnosis `json:"order,omitempty"`
}

// DiagnoseDeliverySnapshot evaluates a consistent read-only snapshot of a
// player's pending head and optional targeted order.
func DiagnoseDeliverySnapshot(
	uid int64,
	scope string,
	pendingCount int64,
	head *DeliveryRowSnapshot,
	target *DeliveryRowSnapshot,
	targetQueried bool,
	itemMax ItemMaxLookup,
) DeliveryStatusReport {
	report := DeliveryStatusReport{
		UID:            uid,
		CatalogChecked: itemMax != nil,
		PendingCount:   pendingCount,
	}
	if head != nil {
		headDiag := diagnoseDeliveryRow(uid, scope, *head, nil, itemMax)
		report.Head = &headDiag
	}
	if targetQueried {
		if target == nil || target.UID != uid || target.Scope != scope {
			report.Order = &DeliveryRecordDiagnosis{
				Found:  false,
				Status: DeliveryDiagNotFound,
			}
		} else {
			orderDiag := diagnoseDeliveryRow(uid, scope, *target, report.Head, itemMax)
			report.Order = &orderDiag
		}
	}
	return report
}

func diagnoseDeliveryRow(
	uid int64,
	scope string,
	row DeliveryRowSnapshot,
	head *DeliveryRecordDiagnosis,
	itemMax ItemMaxLookup,
) DeliveryRecordDiagnosis {
	seqVal := row.Seq
	diag := DeliveryRecordDiagnosis{
		Found:        true,
		Seq:          &seqVal,
		State:        row.State,
		StateVersion: row.StateVersion,
	}
	if row.BlockReason != nil {
		diag.BlockReason = *row.BlockReason
	}
	if row.BlockedSince != nil {
		ts := row.BlockedSince.UTC()
		diag.BlockedSince = &ts
	}
	prize, prizeErr := decodeRawPrize(row.PrizeRaw)
	var d Delivery
	if prizeErr == nil {
		d = Delivery{
			Scope:   row.Scope,
			Store:   row.Store,
			TransID: row.TransID,
			UID:     row.UID,
			Seq:     row.Seq,
			Product: row.Product,
			Cents:   row.Cents,
			Prize:   prize,
		}
	}
	frozenOK := prizeErr == nil && d.Seq > 0 && d.validFrozen() &&
		d.Scope == scope && d.UID == uid && row.Digest != "" && row.Digest == deliveryDigest(d)
	diag.FrozenOK = frozenOK

	switch row.State {
	case deliveryDone:
		return diagnoseDeliveredRow(diag, row, prize, prizeErr, frozenOK)
	case deliveryPending:
		return diagnosePendingRow(diag, row, prize, prizeErr, frozenOK, head, itemMax)
	case deliveryBlocked:
		diag.Status = DeliveryDiagBlocked
		diag.Blocked = true
		return diag
	case deliveryQuarantined:
		diag.Status = DeliveryDiagQuarantined
		diag.Blocked = true
		return diag
	default:
		if prizeErr != nil {
			diag.PrizeStatus = PrizeDiagCorruptJSON
		}
		diag.Status = DeliveryDiagCorruptRow
		diag.Blocked = true
		return diag
	}
}

func diagnoseDeliveredRow(
	diag DeliveryRecordDiagnosis,
	row DeliveryRowSnapshot,
	prize map[int64]uint64,
	prizeErr error,
	frozenOK bool,
) DeliveryRecordDiagnosis {
	switch {
	case prizeErr != nil:
		diag.PrizeStatus = PrizeDiagCorruptJSON
	case !validPrize(prize):
		diag.PrizeStatus = PrizeDiagInvalidBasic
	default:
		// Valid delivered proofs are immutable and never invalidated by later catalog changes.
		diag.PrizeStatus = PrizeDiagOK
	}
	proofValid := frozenOK && diag.PrizeStatus == PrizeDiagOK &&
		row.DeliveredAtSet &&
		row.ProofVersion != nil && *row.ProofVersion > 0 &&
		row.ProofEpoch != nil && *row.ProofEpoch > 0 &&
		row.ProofBootID != nil && nonEmptyTrimmed(*row.ProofBootID) &&
		row.ProofActivationID != nil && nonEmptyTrimmed(*row.ProofActivationID)
	if !proofValid {
		diag.Status = DeliveryDiagProofConflict
		diag.ProofValid = false
		return diag
	}
	diag.Status = DeliveryDiagDelivered
	diag.ProofValid = true
	diag.ProofVersion = *row.ProofVersion
	diag.ProofEpoch = *row.ProofEpoch
	return diag
}

func diagnosePendingRow(
	diag DeliveryRecordDiagnosis,
	row DeliveryRowSnapshot,
	prize map[int64]uint64,
	prizeErr error,
	frozenOK bool,
	head *DeliveryRecordDiagnosis,
	itemMax ItemMaxLookup,
) DeliveryRecordDiagnosis {
	behindHead := head != nil && head.Found && head.Seq != nil && *head.Seq < row.Seq
	if behindHead {
		diag.BlockedByHead = true
		hs := *head.Seq
		diag.HeadSeq = &hs
	}
	hasStrayProof := row.DeliveredAtSet || row.ProofVersion != nil || row.ProofEpoch != nil ||
		row.ProofBootID != nil || row.ProofActivationID != nil
	if !frozenOK || hasStrayProof {
		if prizeErr != nil {
			diag.PrizeStatus = PrizeDiagCorruptJSON
		}
		diag.Status = DeliveryDiagCorruptRow
		diag.Blocked = true
		return diag
	}
	if !validPrize(prize) {
		diag.PrizeStatus = PrizeDiagInvalidBasic
		diag.Status = DeliveryDiagBlockedPrize
		diag.Blocked = true
		return diag
	}
	if itemMax == nil {
		diag.PrizeStatus = PrizeDiagCatalogUnknown
		diag.Status = DeliveryDiagPendingCatalogUnknown
		diag.Blocked = behindHead
		return diag
	}
	for _, entry := range canonicalPrizeEntries(prize) {
		maxAmt, ok := itemMax(entry.ID)
		if !ok {
			diag.PrizeStatus = PrizeDiagUnknownItem
			diag.Status = DeliveryDiagBlockedPrize
			diag.Blocked = true
			return diag
		}
		if maxAmt > math.MaxInt64 {
			maxAmt = math.MaxInt64
		}
		if entry.Count > maxAmt {
			diag.PrizeStatus = PrizeDiagExceedsItemMax
			diag.Status = DeliveryDiagBlockedPrize
			diag.Blocked = true
			return diag
		}
	}
	diag.PrizeStatus = PrizeDiagOK
	if behindHead {
		diag.Status = DeliveryDiagBlockedBehindHead
		diag.Blocked = true
		return diag
	}
	diag.Status = DeliveryDiagPending
	diag.Blocked = false
	return diag
}

// InspectDeliveryStatus queries settlement_scope and payment_deliveries inside
// a single REPEATABLE READ READ ONLY transaction using SELECT privileges only.
// It never runs DDL, never modifies rows, never checks PANTHEON_PAYMENT_DELIVERY,
// and never lets a corrupt queue head mask an explicitly queried order.
func InspectDeliveryStatus(
	ctx context.Context,
	db *pg.DB,
	scope string,
	query DeliveryStatusQuery,
	itemMax ItemMaxLookup,
) (DeliveryStatusReport, error) {
	if db == nil || !nonEmptyTrimmed(scope) || !query.Valid() {
		return DeliveryStatusReport{}, ErrInvalid
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return DeliveryStatusReport{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var storedScope string
	err = tx.QueryRow(ctx, "SELECT scope FROM settlement_scope WHERE singleton").Scan(&storedScope)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeliveryStatusReport{}, ErrConflict
	}
	if err != nil {
		return DeliveryStatusReport{}, err
	}
	if storedScope != scope {
		return DeliveryStatusReport{}, ErrConflict
	}

	var pendingCount int64
	err = tx.QueryRow(ctx, `SELECT count(*)
FROM payment_deliveries
WHERE scope=$1 AND uid=$2 AND state='pending'`, scope, query.UID).Scan(&pendingCount)
	if err != nil {
		return DeliveryStatusReport{}, err
	}

	headRow, err := queryDeliveryRowTx(ctx, tx, `SELECT
 seq, scope, store, trans_id, uid, product, cents, prize, digest, state, state_version, block_reason, blocked_since,
 delivered_at IS NOT NULL, proof_version, proof_epoch, proof_boot_id, proof_activation_id
FROM payment_deliveries
WHERE scope=$1 AND uid=$2 AND state='pending'
ORDER BY seq ASC
LIMIT 1`, scope, query.UID)
	if err != nil {
		return DeliveryStatusReport{}, err
	}

	targetQueried := query.Store != "" && query.TransID != ""
	var targetRow *DeliveryRowSnapshot
	if targetQueried {
		targetRow, err = queryDeliveryRowTx(ctx, tx, `SELECT
 seq, scope, store, trans_id, uid, product, cents, prize, digest, state, state_version, block_reason, blocked_since,
 delivered_at IS NOT NULL, proof_version, proof_epoch, proof_boot_id, proof_activation_id
FROM payment_deliveries
WHERE scope=$1 AND store=$2 AND trans_id=$3 AND uid=$4`, scope, query.Store, query.TransID, query.UID)
		if err != nil {
			return DeliveryStatusReport{}, err
		}
	}

	return DiagnoseDeliverySnapshot(query.UID, scope, pendingCount, headRow, targetRow, targetQueried, itemMax), nil
}

func queryDeliveryRowTx(ctx context.Context, tx pgx.Tx, sql string, args ...any) (*DeliveryRowSnapshot, error) {
	var row DeliveryRowSnapshot
	err := tx.QueryRow(ctx, sql, args...).Scan(
		&row.Seq,
		&row.Scope,
		&row.Store,
		&row.TransID,
		&row.UID,
		&row.Product,
		&row.Cents,
		&row.PrizeRaw,
		&row.Digest,
		&row.State,
		&row.StateVersion,
		&row.BlockReason,
		&row.BlockedSince,
		&row.DeliveredAtSet,
		&row.ProofVersion,
		&row.ProofEpoch,
		&row.ProofBootID,
		&row.ProofActivationID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}
