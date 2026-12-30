package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-pantheon/fabrica-kit/profile"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/userregister"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	devAdminInitializedField = "dev_admin_initialized"
	deliveryReceiptField     = "payment_delivery_receipt"
)

var errInvalidDeliveryReceipt = errors.New("invalid player payment_delivery_receipt")

type UserPersister struct {
	uid             int64
	localSID        int64
	docSID          atomic.Int64
	token           ownership.Token
	version         int64
	deliveryReceipt *settlement.DeliveryProof
	user            *userobj.User
	do              *domain.UserDomain
}

func (s *UserPersister) allowsSID(sid int64) bool {
	if sid <= 0 || sid != s.localSID {
		return false
	}
	cur := s.docSID.Load()
	return cur == sid || (cur == 0 && sid == startup.DefaultServerID)
}

func (s *UserPersister) validateSID(sid int64) error {
	if sid < 0 {
		return errors.New("invalid player sid")
	}
	if sid > 0 && sid != s.localSID {
		return ownership.ErrWrongServer
	}
	if sid == 0 && s.localSID != startup.DefaultServerID {
		return ownership.ErrWrongServer
	}
	return nil
}

func newUserPersisterWithSID(ctx context.Context, do *domain.UserDomain, uid int64, allowCreate bool, localSID int64) (life.Persistent, bool, error) {
	if localSID <= 0 {
		return nil, false, ownership.ErrWrongServer
	}
	var create bson.M
	if allowCreate {
		// A crash before the first checkpoint leaves an explicit, resumable reservation.
		create = bson.M{"version": int64(0), "sid": int64(0), "server_version": profile.Version(), "modules": bson.M{}, "initializing": true}
	}
	token, raw, err := do.Acquire(ctx, uid, create)
	if err != nil {
		return nil, false, err
	}
	s := &UserPersister{uid: uid, localSID: localSID, token: token, do: do, user: userobj.NewUser(uid)}
	s.user.DeliveryValid = s.Valid
	s.version, _ = raw.Lookup("version").AsInt64OK()
	born, err := s.restore(raw, allowCreate)
	if err != nil {
		release, cancel := context.WithTimeout(context.Background(), constants.WorkerPersistTimeout)
		defer cancel()
		return nil, false, errors.Join(err, s.Release(release))
	}
	return s, born, nil
}

func (s *UserPersister) restore(raw bson.Raw, allowCreate bool) (bool, error) {
	if !s.Valid() {
		return false, ownership.ErrFenced
	}
	p := new(dbv1.UserProto)
	if err := bson.Unmarshal(raw, p); err != nil {
		return false, err
	}
	if p.Id != s.uid || p.Modules == nil || raw.Lookup("server_version").Type != bson.TypeString {
		return false, errors.New("invalid player document")
	}
	for _, field := range []string{"id", "sid", "version"} {
		kind := raw.Lookup(field).Type
		if kind != bson.TypeInt32 && kind != bson.TypeInt64 {
			return false, fmt.Errorf("invalid player %s", field)
		}
	}
	born, ok := raw.Lookup("initializing").BooleanOK()
	if !ok || p.Version < 0 || p.Sid < 0 || born != (p.Version == 0) || (born && (p.Sid != 0 || len(p.Modules) != 0)) {
		return false, errors.New("invalid player initialization state")
	}
	if !born {
		if err := s.validateSID(p.Sid); err != nil {
			return false, err
		}
	}
	marker := raw.Lookup(devAdminInitializedField)
	initialized, valid := marker.BooleanOK()
	if (marker.Type != 0 && !valid) || (born && initialized) {
		return false, errors.New("invalid player dev_admin_initialized")
	}
	receipt, err := decodeDeliveryProof(raw, s.uid, p.Version, born)
	if err != nil {
		return false, err
	}
	if born && !allowCreate {
		return false, ownership.ErrMissing
	}
	if !born {
		if err := ValidatePlayerModules(raw, nil); err != nil {
			return false, err
		}
	}
	if err := s.validateDecodedModules(raw, p); err != nil {
		return false, err
	}
	if err := s.user.DecodeServer(p); err != nil {
		return false, err
	}
	if born {
		s.user.SID = s.localSID
	}
	s.docSID.Store(s.user.SID)
	s.user.DevAdminInitialized = initialized
	s.deliveryReceipt = cloneDeliveryProof(receipt)
	s.user.DeliveryReceipt = cloneDeliveryProof(receipt)
	s.user.DeliveryConfirmed = nil
	s.user.DeliveryPending = nil
	s.user.SetNewborn(born)
	return born, nil
}

func (s *UserPersister) validateDecodedModules(raw bson.Raw, p *dbv1.UserProto) error {
	for key, mod := range p.Modules {
		if mod == nil || mod.Module == nil || s.user.Module(life.ModuleKey(key)) == nil {
			return fmt.Errorf("unsupported player module %q", key)
		}
		for id, hero := range mod.GetHeroList().GetHeroes() {
			if hero == nil || hero.Id != id {
				return errors.New("invalid player hero id")
			}
		}
		if storage := mod.GetStorage(); storage != nil {
			for id, recovery := range storage.RecoveryInfos {
				if recovery == nil || recovery.DataId != id {
					return errors.New("invalid player item recovery id")
				}
			}
			items := raw.Lookup("modules", key, "storage", "items")
			if err := storageobj.ValidateItemBalances(items, storage.Items); err != nil {
				return err
			}
		}
	}
	return nil
}

// EncodePlayerSnapshot builds the complete business update. Its values borrow p until Save returns.
func EncodePlayerSnapshot(user *userobj.User, p *dbv1.UserProto) (bson.M, error) {
	keys := userregister.AllModuleKeys()
	if err := user.EncodeServer(p, keys); err != nil {
		return nil, err
	}
	// The generated BSON decoder expects the protobuf oneof field name directly
	// under each module key, without the Go interface's extra "module" wrapper.
	modules := make(bson.M, len(p.Modules))
	for _, key := range keys {
		module := p.Modules[string(key)]
		if module == nil || module.Module == nil {
			return nil, fmt.Errorf("missing player module %q", key)
		}
		m := module.ProtoReflect()
		field := m.WhichOneof(m.Descriptor().Oneofs().Get(0))
		if field == nil {
			return nil, fmt.Errorf("empty player module %q", key)
		}
		modules[string(key)] = bson.M{string(field.Name()): m.Get(field).Message().Interface()}
	}
	set := bson.M{"sid": p.Sid, "server_version": p.ServerVersion, "modules": modules, "initializing": false}
	if user.DevAdminInitialized {
		set[devAdminInitializedField] = true
	}
	if user.DeliveryReceipt != nil {
		if user.DeliveryReceipt.Version > user.Version {
			return nil, errors.New("invalid player payment_delivery_receipt version")
		}
		receiptDoc, err := encodeDeliveryProof(user.DeliveryReceipt, user.ID)
		if err != nil {
			return nil, err
		}
		set[deliveryReceiptField] = receiptDoc
	}
	return set, nil
}

func (s *UserPersister) Save(ctx context.Context) error {
	if !s.Valid() {
		return ownership.ErrFenced
	}
	if s.version < 0 || s.version == math.MaxInt64 {
		return errors.New("invalid player version")
	}
	if s.user.Version != s.version {
		return errors.New("player version mismatch")
	}
	if err := s.validateSID(s.user.SID); err != nil {
		return err
	}
	if !reflect.DeepEqual(s.user.DeliveryReceipt, s.deliveryReceipt) {
		return errors.New("cannot mutate durable payment_delivery_receipt")
	}
	var candidate *settlement.DeliveryProof
	if s.user.DeliveryPending != nil {
		pending := s.user.DeliveryPending
		if !pending.Valid() || pending.UID != s.uid {
			return errors.New("invalid pending payment delivery")
		}
		if s.deliveryReceipt != nil && sameDeliveryKey(s.deliveryReceipt.Order, *pending) {
			return errors.New("duplicate pending payment delivery")
		}
		candidate = &settlement.DeliveryProof{
			Order:        cloneDelivery(*pending),
			Version:      s.version + 1,
			Epoch:        s.token.Epoch,
			BootID:       s.token.BootID,
			ActivationID: s.token.ActivationID,
		}
		if !candidate.Valid() {
			return errors.New("invalid payment_delivery_receipt proof")
		}
	}
	p := dbv1.UserProtoPool.Get()
	defer dbv1.UserProtoPool.Put(p)
	set, err := EncodePlayerSnapshot(s.user, p)
	if err != nil {
		return err
	}
	if candidate != nil {
		receiptDoc, err := encodeDeliveryProof(candidate, s.uid)
		if err != nil {
			return err
		}
		set[deliveryReceiptField] = receiptDoc
	}
	if err := s.do.Save(ctx, s.uid, s.token, s.version, set); err != nil {
		return err
	}
	s.version++
	s.user.Version = s.version
	s.docSID.Store(s.user.SID)
	if candidate != nil {
		s.deliveryReceipt = cloneDeliveryProof(candidate)
		s.user.DeliveryReceipt = cloneDeliveryProof(candidate)
		s.user.DeliveryConfirmed = nil
		s.user.DeliveryPending = nil
	}
	return nil
}

func cloneDelivery(d settlement.Delivery) settlement.Delivery {
	d.Prize = maps.Clone(d.Prize)
	return d
}

func cloneDeliveryProof(p *settlement.DeliveryProof) *settlement.DeliveryProof {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Order = cloneDelivery(p.Order)
	return &cp
}

func sameDeliveryKey(a, b settlement.Delivery) bool {
	return a.Scope == b.Scope && a.Store == b.Store && a.TransID == b.TransID
}

func encodeDeliveryProof(proof *settlement.DeliveryProof, uid int64) (bson.D, error) {
	if proof == nil || !proof.Valid() || proof.Order.UID != uid {
		return nil, errors.New("invalid player payment_delivery_receipt")
	}
	ids := make([]int64, 0, len(proof.Order.Prize))
	for id, amount := range proof.Order.Prize {
		if id <= 0 || amount == 0 || amount > math.MaxInt64 {
			return nil, errors.New("invalid player payment_delivery_receipt prize")
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, errors.New("invalid player payment_delivery_receipt prize")
	}
	slices.Sort(ids)
	prize := make(bson.D, 0, len(ids))
	for _, id := range ids {
		prize = append(prize, bson.E{Key: strconv.FormatInt(id, 10), Value: int64(proof.Order.Prize[id])})
	}
	return bson.D{
		{Key: "scope", Value: proof.Order.Scope},
		{Key: "store", Value: proof.Order.Store},
		{Key: "trans_id", Value: proof.Order.TransID},
		{Key: "uid", Value: proof.Order.UID},
		{Key: "seq", Value: proof.Order.Seq},
		{Key: "product", Value: proof.Order.Product},
		{Key: "cents", Value: proof.Order.Cents},
		{Key: "prize", Value: prize},
		{Key: "version", Value: proof.Version},
		{Key: "epoch", Value: proof.Epoch},
		{Key: "boot_id", Value: proof.BootID},
		{Key: "activation_id", Value: proof.ActivationID},
	}, nil
}

func decodeDeliveryProof(raw bson.Raw, uid, docVersion int64, born bool) (*settlement.DeliveryProof, error) {
	val, found, err := lookupDeliveryReceipt(raw)
	if err != nil {
		return nil, errInvalidDeliveryReceipt
	}
	if !found {
		return nil, nil
	}
	if born {
		return nil, errInvalidDeliveryReceipt
	}
	doc, ok := val.DocumentOK()
	if !ok {
		return nil, errInvalidDeliveryReceipt
	}
	entries, err := doc.Elements()
	if err != nil {
		return nil, errInvalidDeliveryReceipt
	}
	const expectedFields = 12
	seen := make(map[string]bool, expectedFields)
	var proof settlement.DeliveryProof
	strFields := map[string]*string{
		"scope":         &proof.Order.Scope,
		"store":         &proof.Order.Store,
		"trans_id":      &proof.Order.TransID,
		"boot_id":       &proof.BootID,
		"activation_id": &proof.ActivationID,
	}
	intFields := map[string]*int64{
		"uid":     &proof.Order.UID,
		"seq":     &proof.Order.Seq,
		"product": &proof.Order.Product,
		"cents":   &proof.Order.Cents,
		"version": &proof.Version,
		"epoch":   &proof.Epoch,
	}
	for _, entry := range entries {
		key := entry.Key()
		if seen[key] {
			return nil, errInvalidDeliveryReceipt
		}
		seen[key] = true
		if err := assignDeliveryField(&proof, key, entry.Value(), strFields, intFields); err != nil {
			return nil, err
		}
	}
	if len(seen) != expectedFields || !proof.Valid() || proof.Order.UID != uid || proof.Version > docVersion {
		return nil, errInvalidDeliveryReceipt
	}
	if own, ok := raw.Lookup("ownership").DocumentOK(); ok {
		if epoch, ok := strictBSONInt64(own.Lookup("epoch")); ok && proof.Epoch > epoch {
			return nil, errInvalidDeliveryReceipt
		}
	}
	return &proof, nil
}

func lookupDeliveryReceipt(raw bson.Raw) (bson.RawValue, bool, error) {
	entries, err := raw.Elements()
	if err != nil {
		return bson.RawValue{}, false, err
	}
	var (
		found int
		val   bson.RawValue
	)
	for _, entry := range entries {
		if entry.Key() == deliveryReceiptField {
			found++
			val = entry.Value()
		}
	}
	if found > 1 {
		return bson.RawValue{}, false, errInvalidDeliveryReceipt
	}
	return val, found == 1, nil
}

func assignDeliveryField(
	proof *settlement.DeliveryProof,
	key string,
	v bson.RawValue,
	strFields map[string]*string,
	intFields map[string]*int64,
) error {
	if dst, ok := strFields[key]; ok {
		s, ok := v.StringValueOK()
		if !ok {
			return errInvalidDeliveryReceipt
		}
		*dst = s
		return nil
	}
	if dst, ok := intFields[key]; ok {
		n, ok := strictBSONInt64(v)
		if !ok {
			return errInvalidDeliveryReceipt
		}
		*dst = n
		return nil
	}
	if key == "prize" {
		prize, err := decodeDeliveryPrize(v)
		if err != nil {
			return err
		}
		proof.Order.Prize = prize
		return nil
	}
	return errInvalidDeliveryReceipt
}

func decodeDeliveryPrize(v bson.RawValue) (map[int64]uint64, error) {
	doc, ok := v.DocumentOK()
	if !ok {
		return nil, errors.New("invalid player payment_delivery_receipt")
	}
	entries, err := doc.Elements()
	if err != nil || len(entries) == 0 {
		return nil, errors.New("invalid player payment_delivery_receipt")
	}
	prize := make(map[int64]uint64, len(entries))
	for _, entry := range entries {
		key := entry.Key()
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != key {
			return nil, errors.New("invalid player payment_delivery_receipt")
		}
		if _, dup := prize[id]; dup {
			return nil, errors.New("invalid player payment_delivery_receipt")
		}
		amount, ok := strictBSONInt64(entry.Value())
		if !ok || amount <= 0 {
			return nil, errors.New("invalid player payment_delivery_receipt")
		}
		prize[id] = uint64(amount)
	}
	return prize, nil
}

func strictBSONInt64(v bson.RawValue) (int64, bool) {
	if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
		return 0, false
	}
	return v.AsInt64OK()
}

func (s *UserPersister) Release(ctx context.Context) error {
	if !s.Valid() {
		return ownership.ErrFenced
	}
	return s.do.Release(ctx, s.uid, s.token, s.version)
}
func (s *UserPersister) Valid() bool            { return s.do.Valid(s.token) }
func (s *UserPersister) Token() ownership.Token { return s.token }
func (s *UserPersister) ID() int64              { return s.uid }
func (s *UserPersister) UnsafeObject() any      { return s.user }

// Derive both the oneof name (e.g. hero_list for hero) and the BSON field
// types from the same registered encoders that produce Save's documents.
type moduleShape struct {
	name string
	body reflect.Type
}

var moduleShapes = sync.OnceValue(func() map[life.ModuleKey]moduleShape {
	shapes := make(map[life.ModuleKey]moduleShape)
	userregister.ForEach(func(key life.ModuleKey, create life.NewModuleFunc) {
		module := dbv1.EncodeUserModuleProto(create())
		if module == nil || module.Module == nil {
			return
		}
		defer dbv1.UserModuleProtoPool.Put(module)
		m := module.ProtoReflect()
		field := m.WhichOneof(m.Descriptor().Oneofs().Get(0))
		shapes[key] = moduleShape{string(field.Name()), reflect.TypeOf(m.Get(field).Message().Interface())}
	})
	return shapes
})

// ValidatePlayerModules checks the complete set on restore and only the
// requested modules on a projected admin read. The BSON oneof decoder alone
// accepts multiple variants and silently fills missing fields with zeros.
func ValidatePlayerModules(raw bson.Raw, projection []life.ModuleKey) error {
	if len(projection) == 0 {
		projection = userregister.AllModuleKeys()
	}
	modules, ok := raw.Lookup("modules").DocumentOK()
	if !ok {
		return errors.New("invalid player modules")
	}
	if _, err := modules.IndexErr(uint(len(projection))); err == nil {
		return errors.New("unexpected player modules")
	}
	shapes := moduleShapes()
	for _, key := range projection {
		shape, known := shapes[key]
		wrapper, ok := modules.Lookup(string(key)).DocumentOK()
		if !known || !ok {
			return fmt.Errorf("unknown or missing player module %q", key)
		}
		if _, err := wrapper.IndexErr(1); err == nil || !matchesBSON(wrapper.Lookup(shape.name), shape.body) {
			return fmt.Errorf("invalid player module %q", key)
		}
	}
	return nil
}

// Check wire types before accepting Go's numeric conversions. All generated
// maps are written as documents, while a nil slice is written as BSON null.
func matchesBSON(v bson.RawValue, typ reflect.Type) bool {
	switch typ.Kind() {
	case reflect.Pointer:
		return matchesBSON(v, typ.Elem())
	case reflect.Struct:
		return matchesDocument(v, typ)
	case reflect.Map:
		return matchesMap(v, typ)
	case reflect.Slice:
		return matchesSlice(v, typ)
	case reflect.String:
		return v.Type == bson.TypeString
	case reflect.Bool:
		return v.Type == bson.TypeBoolean
	case reflect.Int32, reflect.Int64, reflect.Uint64:
		return v.Type == bson.TypeInt32 || v.Type == bson.TypeInt64
	default:
		return false
	}
}

func matchesDocument(v bson.RawValue, typ reflect.Type) bool {
	doc, ok := v.DocumentOK()
	if !ok {
		return false
	}
	var fields uint
	for field := range typ.Fields() {
		name := field.Tag.Get("bson")
		if name == "" {
			continue
		}
		fields++
		if !matchesBSON(doc.Lookup(name), field.Type) {
			return false
		}
	}
	_, err := doc.IndexErr(fields)
	return err != nil
}

func matchesMap(v bson.RawValue, typ reflect.Type) bool {
	doc, ok := v.DocumentOK()
	if !ok {
		return false
	}
	entries, err := doc.Elements()
	if err != nil {
		return false
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := entry.Key()
		if typ.Key().Kind() == reflect.Int64 {
			id, err := strconv.ParseInt(key, 10, 64)
			if err != nil || strconv.FormatInt(id, 10) != key {
				return false
			}
		}
		if seen[key] || !matchesBSON(entry.Value(), typ.Elem()) {
			return false
		}
		seen[key] = true
	}
	return true
}

func matchesSlice(v bson.RawValue, typ reflect.Type) bool {
	if v.Type == bson.TypeNull {
		return true
	}
	a, ok := v.ArrayOK()
	if !ok {
		return false
	}
	values, err := a.Values()
	if err != nil {
		return false
	}
	for _, item := range values {
		if !matchesBSON(item, typ.Elem()) {
			return false
		}
	}
	return true
}
