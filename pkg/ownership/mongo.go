package ownership

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

var errInvalid = errors.New("invalid ownership fields")

type operation struct {
	id              int64
	before, after   Token
	version         int64
	receipt, digest string
	data            bson.Raw
}

func (o *operation) acquiring() bool { return o.after.Epoch != o.before.Epoch }
func (o *operation) releasing() bool { return o.after.BootID == "" }

type backend interface {
	read(context.Context, int64) (bson.Raw, error)
	write(context.Context, *operation) (bson.Raw, error)
}

type collection struct {
	*mongo.Collection
	key string
}

func NewStore(coll *mongo.Collection, keyField string, node Node) *Store {
	primary := coll.Clone(options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()))
	return &Store{node: node, key: keyField, db: collection{primary, keyField}, budget: resolveLimit}
}

func (c collection) read(ctx context.Context, id int64) (bson.Raw, error) {
	raw, err := c.FindOne(ctx, bson.M{c.key: id}).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrMissing
	}
	return raw, err
}

func number(v bson.RawValue) (int64, bool) {
	if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
		return 0, false
	}
	return v.AsInt64OK()
}

type record struct {
	token                  Token
	version                int64
	closed                 bool
	change, commit, digest string
}

func decode(raw bson.Raw, key string, id int64) (record, error) {
	var r record
	k, ok := number(raw.Lookup(key))
	if !ok || k != id {
		return r, errInvalid
	}
	r.version, ok = number(raw.Lookup("version"))
	if !ok || r.version < 0 {
		return r, errInvalid
	}
	if v := raw.Lookup("closed"); v.Type != 0 {
		r.closed, ok = v.BooleanOK()
		if !ok {
			return r, errInvalid
		}
	}
	meta, ok := raw.Lookup("ownership").DocumentOK()
	if !ok {
		return r, errInvalid
	}
	epoch, e := meta.Lookup("epoch").Int64OK()
	bootID, b := meta.Lookup("boot").StringValueOK()
	activation, a := meta.Lookup("activation").StringValueOK()
	if !e || !b || !a || epoch < 1 || (bootID == "") != (activation == "") {
		return r, errInvalid
	}
	r.token = Token{epoch, bootID, activation}
	r.change, _ = meta.Lookup("change").StringValueOK()
	r.commit, _ = meta.Lookup("commit").StringValueOK()
	r.digest, _ = meta.Lookup("digest").StringValueOK()
	if r.change == "" || (bootID != "" && r.change != activation) {
		return r, errInvalid
	}
	if r.version > 0 {
		var digest [sha256.Size]byte
		if r.commit == "" || len(r.digest) != hex.EncodedLen(len(digest)) {
			return r, errInvalid
		}
		if _, err := hex.Decode(digest[:], []byte(r.digest)); err != nil {
			return r, errInvalid
		}
	}
	return r, nil
}

// ValidSavedSnapshot checks metadata on a projected read of an open entity
// that has completed Save. It neither acquires ownership nor requires a live boot.
func ValidSavedSnapshot(raw bson.Raw, key string, id int64) bool {
	r, err := decode(raw, key, id)
	return err == nil && !r.closed && r.version > 0
}

func validFields(m bson.M, create bool) bool {
	for k := range m {
		if k == "" || strings.HasPrefix(k, "$") || strings.ContainsAny(k, ".\x00") {
			return false
		}
		switch k {
		case "ownership":
			return false
		case "_id", "id", "version":
			if !create {
				return false
			}
		case "closed":
			if _, ok := m[k].(bool); !ok {
				return false
			}
		}
	}
	return true
}

func (o *operation) insert(key string, create bson.M) error {
	if !validFields(create, true) || create["closed"] == true {
		return errInvalid
	}
	doc := maps.Clone(create)
	if _, ok := doc[key]; !ok {
		doc[key] = o.id
	}
	if key != "_id" {
		if _, exists := doc["_id"]; exists {
			return errInvalid
		}
		doc["_id"] = bson.NewObjectID()
	}
	meta := bson.M{"epoch": o.after.Epoch, "boot": o.after.BootID, "activation": o.after.ActivationID, "change": o.receipt}
	// Version zero is an uncommitted reservation. An imported positive
	// version must have a receipt from its very first write.
	encoded, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	version, ok := number(bson.Raw(encoded).Lookup("version"))
	if !ok || version < 0 {
		return errInvalid
	}
	if version > 0 {
		hash := sha256.Sum256(encoded)
		meta["commit"], meta["digest"] = o.receipt, hex.EncodeToString(hash[:])
	}
	doc["ownership"] = meta
	raw, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	r, err := decode(raw, key, o.id)
	if err != nil {
		return err
	}
	o.data, o.version = raw, r.version
	return nil
}

func (o *operation) snapshot(set bson.M) error {
	if !validFields(set, false) {
		return errInvalid
	}
	data, err := bson.Marshal(set)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(data)
	o.digest = hex.EncodeToString(hash[:])
	// Freeze the exact encoded values that were hashed, including nested maps.
	var fields bson.Raw = data
	elements, err := fields.Elements()
	if err != nil {
		return err
	}
	updates := bson.M{"ownership.commit": o.receipt, "ownership.digest": o.digest}
	for _, el := range elements {
		updates[el.Key()] = el.Value()
	}
	o.data, err = bson.Marshal(updates)
	return err
}

func (o *operation) mutation(key string) (bson.M, bson.M) {
	filter := bson.M{key: o.id, "ownership.epoch": o.before.Epoch, "ownership.boot": o.before.BootID, "ownership.activation": o.before.ActivationID}
	if !o.releasing() {
		filter["closed"] = bson.M{"$ne": true}
	}
	if !o.acquiring() {
		filter["version"] = o.version
	}
	if o.before == o.after {
		return filter, bson.M{"$set": o.data, "$inc": bson.M{"version": int64(1)}}
	}
	update := bson.M{"$set": bson.M{"ownership.boot": o.after.BootID, "ownership.activation": o.after.ActivationID, "ownership.change": o.receipt}}
	if o.acquiring() {
		update["$inc"] = bson.M{"ownership.epoch": int64(1)}
	}
	return filter, update
}

// RunCommand avoids the collection driver's retryable-write path. The only
// recovery after an ambiguous response is a primary majority read.
func (c collection) write(ctx context.Context, o *operation) (bson.Raw, error) {
	wc := bson.E{Key: "writeConcern", Value: bson.M{"w": "majority"}}
	var cmd bson.D
	switch {
	case o.before.Epoch == 0:
		cmd = bson.D{{Key: "insert", Value: c.Name()}, {Key: "documents", Value: bson.A{o.data}}, wc}
	case o.acquiring():
		q, u := o.mutation(c.key)
		cmd = bson.D{{Key: "findAndModify", Value: c.Name()}, {Key: "query", Value: q}, {Key: "update", Value: u}, {Key: "new", Value: true}, wc}
	default:
		q, u := o.mutation(c.key)
		cmd = bson.D{{Key: "update", Value: c.Name()}, {Key: "updates", Value: bson.A{bson.M{"q": q, "u": u, "multi": false}}}, wc}
	}

	raw, err := c.Database().RunCommand(ctx, cmd, options.RunCmd().SetReadPreference(readpref.Primary())).Raw()
	if err != nil {
		return nil, err
	}
	if raw.Lookup("writeConcernError").Type != 0 || raw.Lookup("writeErrors").Type != 0 {
		return nil, ErrUnknown
	}
	if o.acquiring() && o.before.Epoch != 0 {
		if result, ok := raw.Lookup("value").DocumentOK(); ok {
			return result, nil
		}
		return nil, ErrFenced
	}
	if n, ok := number(raw.Lookup("n")); !ok || n != 1 {
		return nil, ErrFenced
	}
	return o.data, nil
}
