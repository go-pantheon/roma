package settlement

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
)

const (
	DeliveryEnv         = "PANTHEON_PAYMENT_DELIVERY"
	deliveryPending     = "pending"
	deliveryDone        = "delivered"
	deliveryBlocked     = "blocked"
	deliveryQuarantined = "quarantined"

	BlockReasonInvalidPrize  = "invalid_prize"
	BlockReasonUnknownItem   = "unknown_item"
	BlockReasonCapacity      = "capacity"
	BlockReasonApplyFailed   = "apply_failed"
	BlockReasonProofConflict = "proof_conflict"
	BlockReasonCorruptRow    = "corrupt_row"
)

// ValidBlockReason reports whether reason is one of the bounded soft-state
// block/quarantine reasons aligned with Player delivery observability.
func ValidBlockReason(reason string) bool {
	switch reason {
	case BlockReasonInvalidPrize,
		BlockReasonUnknownItem,
		BlockReasonCapacity,
		BlockReasonApplyFailed,
		BlockReasonProofConflict,
		BlockReasonCorruptRow:
		return true
	default:
		return false
	}
}

type Delivery struct {
	Scope   string           `json:"scope" bson:"scope"`
	Store   string           `json:"store" bson:"store"`
	TransID string           `json:"trans_id" bson:"trans_id"`
	UID     int64            `json:"uid" bson:"uid"`
	Seq     int64            `json:"seq" bson:"seq"`
	Product int64            `json:"product" bson:"product"`
	Cents   int64            `json:"cents" bson:"cents"`
	Prize   map[int64]uint64 `json:"prize" bson:"prize"`
}

func (d Delivery) Valid() bool {
	return d.Seq > 0 && d.validFrozen() && validPrize(d.Prize)
}

func (d Delivery) validFrozen() bool {
	if !nonEmptyTrimmed(d.Scope) || !nonEmptyTrimmed(d.Store) || strings.TrimSpace(d.TransID) == "" {
		return false
	}
	return d.UID > 0 && d.Product > 0 && d.Cents > 0
}

type DeliveryProof struct {
	Order        Delivery `json:"order" bson:"order"`
	Version      int64    `json:"version" bson:"version"`
	Epoch        int64    `json:"epoch" bson:"epoch"`
	BootID       string   `json:"boot_id" bson:"boot_id"`
	ActivationID string   `json:"activation_id" bson:"activation_id"`
}

func (p DeliveryProof) Valid() bool {
	return p.Order.Valid() && p.Version > 0 && p.Epoch > 0 &&
		nonEmptyTrimmed(p.BootID) && nonEmptyTrimmed(p.ActivationID)
}

type DeliveryStore interface {
	Scope() string
	NextPending(context.Context, int64) (*Delivery, error)
	Get(context.Context, Delivery) (*DeliveryProof, error)
	Ack(context.Context, DeliveryProof) error
}

type PendingProbe interface {
	HasPending(ctx context.Context, uid int64) (bool, error)
}

var _ PendingProbe = (*pgDeliveryStore)(nil)

func DeliveryEnabled() (bool, error) {
	raw, ok := os.LookupEnv(DeliveryEnv)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, ErrInvalid
}

func DeliveryScope(profile, color, database string) (string, error) {
	if profile == "" || color == "" || database == "" {
		return "", ErrInvalid
	}
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(profile)) + "/" + encode([]byte(color)) + "/" + encode([]byte(database)), nil
}

func nonEmptyTrimmed(s string) bool {
	return s != "" && strings.TrimSpace(s) == s
}

func validPrize(prize map[int64]uint64) bool {
	if len(prize) == 0 {
		return false
	}
	for id, count := range prize {
		if id <= 0 || count == 0 || count > math.MaxInt64 {
			return false
		}
	}
	return true
}

type canonicalPrizeItem struct {
	ID    int64  `json:"id"`
	Count uint64 `json:"count"`
}

func canonicalPrizeEntries(prize map[int64]uint64) []canonicalPrizeItem {
	entries := make([]canonicalPrizeItem, 0, len(prize))
	for id, count := range prize {
		entries = append(entries, canonicalPrizeItem{ID: id, Count: count})
	}
	slices.SortFunc(entries, func(a, b canonicalPrizeItem) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return entries
}

func encodeRawPrize(prize map[int64]uint64) []byte {
	entries := canonicalPrizeEntries(prize)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, item := range entries {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('"')
		buf.WriteString(strconv.FormatInt(item.ID, 10))
		buf.WriteString(`":`)
		buf.WriteString(strconv.FormatUint(item.Count, 10))
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func encodePrize(prize map[int64]uint64) ([]byte, error) {
	if !validPrize(prize) {
		return nil, ErrInvalid
	}
	return encodeRawPrize(prize), nil
}

func decodeRawPrize(raw []byte) (map[int64]uint64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, ErrConflict
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, ErrConflict
	}

	out := make(map[int64]uint64)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, ErrConflict
		}
		keyStr, ok := keyTok.(string)
		if !ok {
			return nil, ErrConflict
		}
		id, err := strconv.ParseInt(keyStr, 10, 64)
		if err != nil || strconv.FormatInt(id, 10) != keyStr {
			return nil, ErrConflict
		}
		if _, exists := out[id]; exists {
			return nil, ErrConflict
		}

		valTok, err := dec.Token()
		if err != nil {
			return nil, ErrConflict
		}
		num, ok := valTok.(json.Number)
		if !ok {
			return nil, ErrConflict
		}
		count, err := strconv.ParseUint(num.String(), 10, 64)
		if err != nil || strconv.FormatUint(count, 10) != num.String() {
			return nil, ErrConflict
		}
		out[id] = count
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, ErrConflict
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, ErrConflict
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrConflict
	}
	return out, nil
}

func decodePrize(raw []byte) (map[int64]uint64, error) {
	out, err := decodeRawPrize(raw)
	if err != nil {
		return nil, err
	}
	if !validPrize(out) {
		return nil, ErrConflict
	}
	return out, nil
}

func deliveryDigest(d Delivery) string {
	b, _ := json.Marshal(struct {
		Scope   string               `json:"scope"`
		Store   string               `json:"store"`
		TransID string               `json:"trans_id"`
		UID     int64                `json:"uid"`
		Product int64                `json:"product"`
		Cents   int64                `json:"cents"`
		Prize   []canonicalPrizeItem `json:"prize"`
	}{
		Scope:   d.Scope,
		Store:   d.Store,
		TransID: d.TransID,
		UID:     d.UID,
		Product: d.Product,
		Cents:   d.Cents,
		Prize:   canonicalPrizeEntries(d.Prize),
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// EnqueueDeliveryTx appends one frozen payment delivery inside the caller's
// settlement transaction while verifying the persisted settlement scope.
func EnqueueDeliveryTx(ctx context.Context, tx pgx.Tx, d Delivery) error {
	if tx == nil || !d.validFrozen() || d.Seq != 0 {
		return ErrInvalid
	}
	prizeJSON := encodeRawPrize(d.Prize)
	tag, err := tx.Exec(ctx, `INSERT INTO payment_deliveries(scope,store,trans_id,uid,product,cents,prize,digest)
 SELECT s.scope,$2,$3,$4,$5,$6,$7::jsonb,$8
 FROM settlement_scope s
 WHERE s.singleton AND s.scope=$1`,
		d.Scope, d.Store, d.TransID, d.UID, d.Product, d.Cents, prizeJSON, deliveryDigest(d))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

type pgDeliveryStore struct {
	db    *pg.DB
	scope string
}

type deliveryColumnSpec struct {
	dataType string
	notNull  bool
}

var expectedDeliveryColumns = map[string]deliveryColumnSpec{
	"seq":                 {dataType: "bigint", notNull: true},
	"scope":               {dataType: "text", notNull: true},
	"store":               {dataType: "text", notNull: true},
	"trans_id":            {dataType: "text", notNull: true},
	"uid":                 {dataType: "bigint", notNull: true},
	"product":             {dataType: "bigint", notNull: true},
	"cents":               {dataType: "bigint", notNull: true},
	"prize":               {dataType: "jsonb", notNull: true},
	"digest":              {dataType: "text", notNull: true},
	"state":               {dataType: "text", notNull: true},
	"state_version":       {dataType: "bigint", notNull: true},
	"block_reason":        {dataType: "text", notNull: false},
	"blocked_since":       {dataType: "timestamp with time zone", notNull: false},
	"created_at":          {dataType: "timestamp with time zone", notNull: true},
	"delivered_at":        {dataType: "timestamp with time zone", notNull: false},
	"proof_version":       {dataType: "bigint", notNull: false},
	"proof_epoch":         {dataType: "bigint", notNull: false},
	"proof_boot_id":       {dataType: "text", notNull: false},
	"proof_activation_id": {dataType: "text", notNull: false},
}

func OpenDelivery(ctx context.Context, db *pg.DB, scope string) (DeliveryStore, error) {
	if db == nil || !nonEmptyTrimmed(scope) {
		return nil, ErrInvalid
	}
	if err := verifyDeliverySchemaAndPrivileges(ctx, db, scope); err != nil {
		return nil, err
	}
	return &pgDeliveryStore{db: db, scope: scope}, nil
}

func verifyDeliverySchemaAndPrivileges(ctx context.Context, db *pg.DB, scope string) error {
	var (
		scopeOID    *uint32
		tableOID    *uint32
		schemaOK    bool
		scopeReadOK bool
		tableReadOK bool
		tableUpdOK  bool
		relKind     string
	)
	err := db.QueryRowContext(ctx, `SELECT
 to_regclass('settlement_scope')::oid,
 to_regclass('payment_deliveries')::oid`).Scan(&scopeOID, &tableOID)
	if err != nil {
		return err
	}
	if scopeOID == nil || tableOID == nil {
		return errors.New("payment delivery schema not initialized")
	}

	err = db.QueryRowContext(ctx, `SELECT
 c.relkind::text,
 has_schema_privilege(current_user, n.nspname, 'USAGE'),
 has_table_privilege(current_user, $1::oid, 'SELECT'),
 has_table_privilege(current_user, c.oid, 'SELECT'),
 has_table_privilege(current_user, c.oid, 'UPDATE')
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.oid = $2::oid`, *scopeOID, *tableOID).Scan(&relKind, &schemaOK, &scopeReadOK, &tableReadOK, &tableUpdOK)
	if err != nil {
		return err
	}
	if (relKind != "r" && relKind != "p") || !schemaOK || !scopeReadOK || !tableReadOK || !tableUpdOK {
		return errors.New("payment delivery table or privileges invalid")
	}

	var storedScope string
	if err := db.QueryRowContext(ctx, "SELECT scope FROM settlement_scope WHERE singleton").Scan(&storedScope); err != nil {
		return err
	}
	if storedScope == "" || storedScope != scope {
		return ErrConflict
	}

	return verifyDeliveryColumnsAndKeys(ctx, db, *tableOID)
}

func verifyDeliveryColumnsAndKeys(ctx context.Context, db *pg.DB, tableOID uint32) error {
	rows, err := db.QueryContext(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull
FROM pg_attribute a
WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped`, tableOID)
	if err != nil {
		return err
	}
	defer rows.Close()

	found := make(map[string]deliveryColumnSpec, len(expectedDeliveryColumns))
	for rows.Next() {
		var (
			name string
			spec deliveryColumnSpec
		)
		if err := rows.Scan(&name, &spec.dataType, &spec.notNull); err != nil {
			return err
		}
		found[name] = spec
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for name, want := range expectedDeliveryColumns {
		got, ok := found[name]
		if !ok || got != want {
			return errors.New("payment delivery columns mismatch")
		}
	}

	var pkCols []string
	err = db.QueryRowContext(ctx, `SELECT coalesce(array_agg(a.attname ORDER BY k.ord), ARRAY[]::text[])
FROM pg_constraint con
JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
WHERE con.conrelid = $1::oid AND con.contype = 'p'`, tableOID).Scan(&pkCols)
	if err != nil {
		return err
	}
	if !slices.Equal(pkCols, []string{"scope", "store", "trans_id"}) {
		return errors.New("payment delivery primary key mismatch")
	}

	var seqUnique bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM pg_index i
 JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0] AND NOT a.attisdropped
 WHERE i.indrelid = $1::oid AND i.indisunique AND i.indisvalid AND i.indnatts = 1 AND i.indpred IS NULL
   AND a.attname = 'seq'
)`, tableOID).Scan(&seqUnique)
	if err != nil {
		return err
	}
	if !seqUnique {
		return errors.New("payment delivery sequence uniqueness missing")
	}
	return nil
}

func (s *pgDeliveryStore) Scope() string {
	return s.scope
}

func (s *pgDeliveryStore) HasPending(ctx context.Context, uid int64) (bool, error) {
	if uid <= 0 {
		return false, ErrInvalid
	}
	var (
		activeScope string
		hasPending  bool
	)
	err := s.db.QueryRowContext(ctx, `SELECT sc.scope, EXISTS(
 SELECT 1
 FROM payment_deliveries
 WHERE scope=$1 AND uid=$2 AND state='pending'
)
FROM settlement_scope sc
WHERE sc.singleton`, s.scope, uid).Scan(&activeScope, &hasPending)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrConflict
	}
	if err != nil {
		return false, err
	}
	if activeScope != s.scope {
		return false, ErrConflict
	}
	return hasPending, nil
}

func (s *pgDeliveryStore) NextPending(ctx context.Context, uid int64) (*Delivery, error) {
	if uid <= 0 {
		return nil, ErrInvalid
	}
	var (
		activeScope string
		seq         *int64
		rowScope    *string
		store       *string
		transID     *string
		rowUID      *int64
		product     *int64
		cents       *int64
		prizeRaw    []byte
		digest      *string
	)
	err := s.db.QueryRowContext(ctx, `SELECT sc.scope, d.seq, d.scope, d.store, d.trans_id, d.uid, d.product, d.cents, d.prize, d.digest
FROM settlement_scope sc
LEFT JOIN LATERAL (
 SELECT seq, scope, store, trans_id, uid, product, cents, prize, digest
 FROM payment_deliveries
 WHERE scope=$1 AND uid=$2 AND state='pending'
 ORDER BY seq ASC
 LIMIT 1
) d ON true
WHERE sc.singleton`, s.scope, uid).Scan(
		&activeScope, &seq, &rowScope, &store, &transID, &rowUID, &product, &cents, &prizeRaw, &digest,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if activeScope != s.scope {
		return nil, ErrConflict
	}
	if seq == nil {
		return nil, nil
	}
	if rowScope == nil || store == nil || transID == nil || rowUID == nil || product == nil || cents == nil || digest == nil {
		return nil, ErrConflict
	}
	prize, err := decodeRawPrize(prizeRaw)
	if err != nil {
		return nil, err
	}
	d := Delivery{
		Scope:   *rowScope,
		Store:   *store,
		TransID: *transID,
		UID:     *rowUID,
		Seq:     *seq,
		Product: *product,
		Cents:   *cents,
		Prize:   prize,
	}
	if d.Seq <= 0 || !d.validFrozen() || d.Scope != s.scope || d.UID != uid || *digest != deliveryDigest(d) {
		return nil, ErrConflict
	}
	if !d.Valid() {
		return nil, ErrInvalid
	}
	return &d, nil
}

func (s *pgDeliveryStore) Get(ctx context.Context, order Delivery) (*DeliveryProof, error) {
	if !order.Valid() {
		return nil, ErrInvalid
	}
	if order.Scope != s.scope {
		return nil, ErrConflict
	}

	var (
		activeScope  string
		seq          *int64
		rowScope     *string
		store        *string
		transID      *string
		rowUID       *int64
		product      *int64
		cents        *int64
		prizeRaw     []byte
		digest       *string
		state        *string
		version      *int64
		epoch        *int64
		bootID       *string
		activationID *string
	)
	err := s.db.QueryRowContext(ctx, `SELECT sc.scope, d.seq, d.scope, d.store, d.trans_id, d.uid, d.product, d.cents, d.prize, d.digest, d.state,
 d.proof_version, d.proof_epoch, d.proof_boot_id, d.proof_activation_id
FROM settlement_scope sc
LEFT JOIN payment_deliveries d
 ON d.scope=$1 AND d.store=$2 AND d.trans_id=$3
WHERE sc.singleton`, s.scope, order.Store, order.TransID).Scan(
		&activeScope, &seq, &rowScope, &store, &transID, &rowUID,
		&product, &cents, &prizeRaw, &digest, &state,
		&version, &epoch, &bootID, &activationID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if activeScope != s.scope {
		return nil, ErrConflict
	}
	if seq == nil {
		return nil, ErrNotFound
	}
	if rowScope == nil || store == nil || transID == nil || rowUID == nil || product == nil || cents == nil || digest == nil || state == nil {
		return nil, ErrConflict
	}

	prize, err := decodePrize(prizeRaw)
	if err != nil {
		return nil, err
	}
	stored := Delivery{
		Scope:   *rowScope,
		Store:   *store,
		TransID: *transID,
		UID:     *rowUID,
		Seq:     *seq,
		Product: *product,
		Cents:   *cents,
		Prize:   prize,
	}
	if !stored.Valid() || *digest != deliveryDigest(stored) || !reflect.DeepEqual(stored, order) {
		return nil, ErrConflict
	}

	switch *state {
	case deliveryPending:
		if version != nil || epoch != nil || bootID != nil || activationID != nil {
			return nil, ErrConflict
		}
		return nil, nil
	case deliveryDone:
		if version == nil || epoch == nil || bootID == nil || activationID == nil {
			return nil, ErrConflict
		}
		proof := DeliveryProof{
			Order:        stored,
			Version:      *version,
			Epoch:        *epoch,
			BootID:       *bootID,
			ActivationID: *activationID,
		}
		if !proof.Valid() {
			return nil, ErrConflict
		}
		return &proof, nil
	default:
		return nil, ErrConflict
	}
}

func (s *pgDeliveryStore) Ack(ctx context.Context, proof DeliveryProof) error {
	if !proof.Valid() {
		return ErrInvalid
	}
	if proof.Order.Scope != s.scope {
		return ErrConflict
	}
	prizeJSON, err := encodePrize(proof.Order.Prize)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	tag, err := s.db.ExecContext(ctx, `UPDATE payment_deliveries
SET state='delivered',
    delivered_at=CASE WHEN state='pending' THEN now() ELSE delivered_at END,
    proof_version=$9,
    proof_epoch=$10,
    proof_boot_id=$11,
    proof_activation_id=$12
WHERE scope=$1 AND store=$2 AND trans_id=$3
  AND uid=$4 AND seq=$5 AND product=$6 AND cents=$7
  AND digest=$8 AND prize=$13::jsonb
  AND EXISTS(SELECT 1 FROM settlement_scope sc WHERE sc.singleton AND sc.scope=$1)
  AND (
    state='pending'
    OR (
      state='delivered'
      AND proof_version=$9
      AND proof_epoch=$10
      AND proof_boot_id=$11
      AND proof_activation_id=$12
    )
  )`,
		proof.Order.Scope, proof.Order.Store, proof.Order.TransID,
		proof.Order.UID, proof.Order.Seq, proof.Order.Product, proof.Order.Cents,
		deliveryDigest(proof.Order),
		proof.Version, proof.Epoch, proof.BootID, proof.ActivationID,
		prizeJSON,
	)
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
	return ErrConflict
}
