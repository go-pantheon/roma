package core

import (
	"context"
	"errors"
	"fmt"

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
	if born && !allowCreate {
		return false, ownership.ErrMissing
	}
	for key, mod := range p.Modules {
		if mod == nil || mod.Module == nil || s.user.Module(life.ModuleKey(key)) == nil {
			return false, fmt.Errorf("unsupported player module %q", key)
		}
		if storage := mod.GetStorage(); storage != nil {
			items := raw.Lookup("modules", key, "storage", "items")
			if err := storageobj.ValidateItemBalances(items, storage.Items); err != nil {
				return false, err
			}
		}
	}
	if err := s.user.DecodeServer(p); err != nil {
		return false, err
	}
	s.user.SetNewborn(born)
	return born, nil
}

func (s *UserPersister) Save(ctx context.Context) error {
	if !s.Valid() {
		return ownership.ErrFenced
	}
	p := dbv1.UserProtoPool.Get()
	defer dbv1.UserProtoPool.Put(p)
	if err := s.user.EncodeServer(p, userregister.AllModuleKeys()); err != nil {
		return err
	}
	// The generated BSON decoder expects the protobuf oneof field name directly
	// under each module key, without the Go interface's extra "module" wrapper.
	modules := make(bson.M, len(p.Modules))
	for key, module := range p.Modules {
		m := module.ProtoReflect()
		field := m.WhichOneof(m.Descriptor().Oneofs().Get(0))
		if field == nil {
			return fmt.Errorf("empty player module %q", key)
		}
		modules[key] = bson.M{string(field.Name()): m.Get(field).Message().Interface()}
	}
	set := bson.M{"sid": p.Sid, "server_version": p.ServerVersion, "modules": modules, "initializing": false}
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
