package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"

	"github.com/go-pantheon/fabrica-kit/profile"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/userregister"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const devAdminInitializedField = "dev_admin_initialized"

type UserPersister struct {
	uid     int64
	token   ownership.Token
	version int64
	user    *userobj.User
	do      *domain.UserDomain
}

func newUserPersister(ctx context.Context, do *domain.UserDomain, uid int64, allowCreate bool) (life.Persistent, bool, error) {
	var create bson.M
	if allowCreate {
		// A crash before the first checkpoint leaves an explicit, resumable reservation.
		create = bson.M{"version": int64(0), "sid": int64(0), "server_version": profile.Version(), "modules": bson.M{}, "initializing": true}
	}
	token, raw, err := do.Acquire(ctx, uid, create)
	if err != nil {
		return nil, false, err
	}
	s := &UserPersister{uid: uid, token: token, do: do, user: userobj.NewUser(uid)}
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
	if !ok || p.Version < 0 || born != (p.Version == 0) || (born && (p.Sid != 0 || len(p.Modules) != 0)) {
		return false, errors.New("invalid player initialization state")
	}
	marker := raw.Lookup(devAdminInitializedField)
	initialized, valid := marker.BooleanOK()
	if (marker.Type != 0 && !valid) || (born && initialized) {
		return false, errors.New("invalid player dev_admin_initialized")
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
	s.user.DevAdminInitialized = initialized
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
	return set, nil
}

func (s *UserPersister) Save(ctx context.Context) error {
	if !s.Valid() {
		return ownership.ErrFenced
	}
	p := dbv1.UserProtoPool.Get()
	defer dbv1.UserProtoPool.Put(p)
	set, err := EncodePlayerSnapshot(s.user, p)
	if err != nil {
		return err
	}
	if err := s.do.Save(ctx, s.uid, s.token, s.version, set); err != nil {
		return err
	}
	s.version++
	s.user.Version = s.version
	return nil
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
