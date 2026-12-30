package crossprofile

import (
	"context"
	"errors"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	// ReadTimeout bounds a single MongoDB primary read with no fallback.
	ReadTimeout = 2 * time.Second

	userCollectionName = "user"
)

var (
	// ErrNotFound indicates the player has no committed open snapshot on the target server.
	ErrNotFound = errors.New("committed player profile not found")
	// ErrCorruptSnapshot indicates malformed or inconsistent persisted snapshot fields.
	ErrCorruptSnapshot = errors.New("corrupt player profile snapshot")
)

// Reader performs a single direct primary read of a committed player's nickname
// without activating a player worker or acquiring ownership.
type Reader interface {
	ReadCommittedName(ctx context.Context, uid int64) (string, error)
}

// MongoReader directly queries the player MongoDB primary with majority read
// concern for committed self profile nicknames.
type MongoReader struct {
	coll     *mongo.Collection
	localSID startup.ServerID
	timeout  time.Duration
}

// NewMongoReader constructs a direct primary-majority reader on the "user"
// collection bound to localSID.
func NewMongoReader(db *mongo.Database, localSID startup.ServerID) (Reader, error) {
	if db == nil {
		return nil, errors.New("crossprofile: nil mongo database")
	}
	if !localSID.Valid() {
		return nil, startup.ErrInvalidServerID
	}
	coll := db.Collection(
		userCollectionName,
		options.Collection().
			SetReadPreference(readpref.Primary()).
			SetReadConcern(readconcern.Majority()),
	)
	return &MongoReader{
		coll:     coll,
		localSID: localSID,
		timeout:  ReadTimeout,
	}, nil
}

// NewMongoCollectionReader constructs a direct primary-majority reader from an
// existing collection handle bound to localSID.
func NewMongoCollectionReader(coll *mongo.Collection, localSID startup.ServerID) (*MongoReader, error) {
	if coll == nil {
		return nil, errors.New("crossprofile: nil mongo collection")
	}
	if !localSID.Valid() {
		return nil, startup.ErrInvalidServerID
	}
	primary := coll.Clone(
		options.Collection().
			SetReadPreference(readpref.Primary()).
			SetReadConcern(readconcern.Majority()),
	)
	return &MongoReader{
		coll:     primary,
		localSID: localSID,
		timeout:  ReadTimeout,
	}, nil
}

// ReadCommittedName performs a single primary FindOne query for uid and returns
// the committed player nickname. Uncommitted initializing reservations and
// missing documents return ErrNotFound; documents belonging to another server
// return ownership.ErrWrongServer.
func (r *MongoReader) ReadCommittedName(ctx context.Context, uid int64) (string, error) {
	if r == nil || r.coll == nil {
		return "", errors.New("crossprofile: reader not initialized")
	}
	if uid <= 0 {
		return "", ErrInvalidRequest
	}
	if !r.localSID.Valid() {
		return "", startup.ErrInvalidServerID
	}

	timeout := r.timeout
	if timeout <= 0 {
		timeout = ReadTimeout
	}
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	filter := bson.M{"id": uid}
	projection := bson.M{
		"_id":                      0,
		"id":                       1,
		"sid":                      1,
		"version":                  1,
		"initializing":             1,
		"closed":                   1,
		"ownership":                1,
		"modules.basic.basic.name": 1,
	}
	raw, err := r.coll.FindOne(readCtx, filter, options.FindOne().SetProjection(projection)).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return ParseCommittedName(raw, uid, r.localSID)
}

// ParseCommittedName validates a projected player document from MongoDB and
// extracts its committed nickname for uid on localSID.
func ParseCommittedName(raw bson.Raw, uid int64, localSID startup.ServerID) (string, error) {
	if uid <= 0 {
		return "", ErrInvalidRequest
	}
	if !localSID.Valid() {
		return "", startup.ErrInvalidServerID
	}

	docID, ok := strictBSONInt64(raw.Lookup("id"))
	if !ok || docID != uid {
		return "", ErrCorruptSnapshot
	}
	version, ok := strictBSONInt64(raw.Lookup("version"))
	if !ok || version < 0 {
		return "", ErrCorruptSnapshot
	}
	docSID, ok := strictBSONInt64(raw.Lookup("sid"))
	if !ok || docSID < 0 {
		return "", ErrCorruptSnapshot
	}
	initializing, ok := raw.Lookup("initializing").BooleanOK()
	if !ok || initializing != (version == 0) {
		return "", ErrCorruptSnapshot
	}
	if initializing {
		if docSID != 0 {
			return "", ErrCorruptSnapshot
		}
		return "", ErrNotFound
	}

	if closedVal := raw.Lookup("closed"); closedVal.Type != 0 {
		closed, valid := closedVal.BooleanOK()
		if !valid {
			return "", ErrCorruptSnapshot
		}
		if closed {
			return "", ErrNotFound
		}
	}

	if !ownership.ValidSavedSnapshot(raw, "id", uid) {
		return "", ErrCorruptSnapshot
	}

	local := localSID.Int64()
	if docSID > 0 && docSID != local {
		return "", ownership.ErrWrongServer
	}
	if docSID == 0 && local != startup.DefaultServerID {
		return "", ownership.ErrWrongServer
	}

	name, ok := raw.Lookup("modules", "basic", "basic", "name").StringValueOK()
	if !ok {
		return "", ErrCorruptSnapshot
	}
	return name, nil
}

func strictBSONInt64(v bson.RawValue) (int64, bool) {
	if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
		return 0, false
	}
	return v.AsInt64OK()
}
