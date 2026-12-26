package data

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/user/admin/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/directory"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/userregister"
	"github.com/go-pantheon/roma/app/player/internal/core"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

type userMongoRepo struct {
	log         *slog.Logger
	index       *directory.Index
	coll        *mongo.Collection
	repairMu    sync.Mutex
	nextRepair  time.Time
	after, last int64
}

func NewUserMongoRepo(data *mongo.Database, logger *slog.Logger, db *pg.DB) domain.UserRepo {
	return &userMongoRepo{
		log:   logger.With("module", "player/user/admin/data"),
		index: directory.New(db, data.Name()),
		coll:  data.Collection("user", options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority())),
	}
}

func (r *userMongoRepo) GetByID(ctx context.Context, user *dbv1.UserProto, mods []life.ModuleKey) error {
	return r.readPlayer(ctx, user, mods, nil)
}

func (r *userMongoRepo) readPlayer(ctx context.Context, user *dbv1.UserProto, mods []life.ModuleKey, knownName []byte) error {
	if user == nil || user.Id <= 0 {
		return errors.New("positive user id is required")
	}
	filter := bson.M{"id": user.Id, "initializing": false, "version": bson.M{"$gt": 0}}
	if knownName != nil {
		filter["modules.basic.basic.name"] = bson.M{"$ne": string(knownName)}
	}
	projection := bson.M{"_id": 0}
	if len(mods) > 0 {
		projection = bson.M{
			"_id": 0, "id": 1, "sid": 1, "version": 1, "server_version": 1,
			"ownership": 1, "initializing": 1, "closed": 1,
		}
		// Check the presence of omitted modules without returning their payload.
		for _, key := range userregister.AllModuleKeys() {
			if !slices.Contains(mods, key) {
				filter["modules."+string(key)] = bson.M{"$type": "object"}
			}
		}
		for _, mod := range mods {
			projection["modules."+string(mod)] = 1
		}
	}
	result := r.coll.FindOne(ctx, filter, options.FindOne().SetProjection(projection))
	raw, err := result.Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return xerrors.ErrDBRecordNotFound
	}
	if err != nil {
		return fmt.Errorf("querying user %d: %w", user.Id, err)
	}
	if !validPlayerSnapshot(raw, user.Id) {
		return fmt.Errorf("invalid player snapshot for user %d", user.Id)
	}
	if err := core.ValidatePlayerModules(raw, mods); err != nil {
		return err
	}
	return result.Decode(user)
}

// Check projected fields before decoding can turn missing or null values into Go zero values.
func validPlayerSnapshot(raw bson.Raw, id int64) bool {
	initializing, ok := raw.Lookup("initializing").BooleanOK()
	sid := raw.Lookup("sid").Type
	return ok && !initializing &&
		(sid == bson.TypeInt32 || sid == bson.TypeInt64) &&
		raw.Lookup("server_version").Type == bson.TypeString &&
		raw.Lookup("modules").Type == bson.TypeEmbeddedDocument &&
		ownership.ValidSavedSnapshot(raw, "id", id)
}

func listFilter(start, limit int64, conds map[life.ModuleKey]*dbv1.UserModuleProto) (*string, error) {
	if start < 0 || limit <= 0 || limit > profile.MaxPageSize {
		return nil, errors.New("invalid player page")
	}
	if len(conds) == 0 {
		return nil, nil
	}
	basic := conds["basic"].GetBasic()
	if len(conds) != 1 || basic == nil {
		return nil, errors.New("unsupported user filter")
	}
	return &basic.Name, nil
}

func (r *userMongoRepo) GetList(ctx context.Context, start, limit int64, conds map[life.ModuleKey]*dbv1.UserModuleProto, mods []life.ModuleKey) ([]*dbv1.UserProto, int64, error) {
	name, err := listFilter(start, limit, conds)
	if err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r.repair(ctx)
	needBasic := name != nil && len(mods) > 0 && !slices.Contains(mods, "basic")
	if needBasic {
		mods = append(slices.Clip(mods), "basic")
	}

	ids, total, err := r.index.Page(ctx, start, limit, name)
	if err != nil {
		return nil, 0, err
	}
	users := make([]*dbv1.UserProto, 0, len(ids))
	for _, id := range ids {
		u := &dbv1.UserProto{Id: id}
		if err := r.GetByID(ctx, u, mods); err != nil {
			return nil, 0, err
		}
		if name != nil {
			basic := u.Modules["basic"].GetBasic()
			if basic == nil || basic.Name != *name {
				return nil, 0, errors.New("player name changed during pagination")
			}
		}
		if needBasic {
			delete(u.Modules, "basic")
		}
		users = append(users, u)
	}
	return users, total, nil
}

// Run at most one short repair batch per second per service instance.
// A stale filtered page cannot force further writes or unbounded read retries.
func (r *userMongoRepo) repair(ctx context.Context) {
	if !r.repairMu.TryLock() {
		return
	}
	defer r.repairMu.Unlock()
	if time.Now().Before(r.nextRepair) {
		return
	}
	r.nextRepair = time.Now().Add(time.Second)
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	batch, err := r.index.Next(ctx, r.after, r.last)
	if err != nil {
		r.log.WarnContext(ctx, "player directory rotation failed")
		return
	}
	if len(batch) == 0 {
		r.after, r.last = 0, 0
	}
	for _, entry := range batch {
		if ctx.Err() != nil {
			return
		}
		r.after, r.last = entry.ID, entry.Last
		if r.after == r.last {
			r.after, r.last = 0, 0
		}
		if err := r.refresh(ctx, entry); err != nil {
			r.log.WarnContext(ctx, "player directory repair pending", "id", entry.ID)
		}
	}
}

func (r *userMongoRepo) refresh(ctx context.Context, entry directory.Candidate) error {
	u := &dbv1.UserProto{Id: entry.ID}
	// Mongo skips unchanged names. Only a candidate for publication needs
	// the full snapshot, in the same single targeted read.
	err := r.readPlayer(ctx, u, nil, entry.Name)
	if errors.Is(err, xerrors.ErrDBRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	b := u.Modules["basic"].GetBasic()
	if b == nil {
		return errors.New("missing basic module")
	}
	if entry.Name != nil && string(entry.Name) == b.Name {
		return nil
	}
	return r.index.Publish(ctx, u.Id, u.Version, b.Name)
}
