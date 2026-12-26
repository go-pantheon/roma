package settlement

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

type Evidence struct{ c *mongo.Collection }

func NewEvidence(db *mongo.Database) *Evidence {
	opts := options.Collection().SetReadConcern(readconcern.Majority()).SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority())
	return &Evidence{db.Collection("pvp_evidence", opts)}
}

type document struct {
	ID      string `bson:"_id"`
	Terms   Terms  `bson:"terms"`
	Version int64  `bson:"version"`
	Closed  *bool  `bson:"closed"`
	Winner  *int64 `bson:"winner,omitempty"`
	Revoked bool   `bson:"revoked,omitempty"`
	Digest  string `bson:"digest,omitempty"`
}

func (d document) verify(m Match) (Result, error) {
	if d.ID != m.Key || d.Terms != m.Terms || d.Closed == nil {
		return Result{}, ErrConflict
	}
	if d.Revoked {
		if *d.Closed && d.Version == m.Version+1 && d.Winner == nil && d.Digest == "" {
			return Result{}, ErrCancelled
		}
		return Result{}, ErrConflict
	}
	if !*d.Closed && d.Version == m.Version && d.Winner == nil && d.Digest == "" {
		return Result{}, ErrPending
	}
	if !*d.Closed || d.Version != m.Version+1 || d.Winner == nil || d.Digest != m.digest(*d.Winner) {
		return Result{}, ErrConflict
	}
	return m.check(Agreement{m.Terms, *d.Winner})
}

func (e *Evidence) read(ctx context.Context, m Match) (Result, error) {
	var d document
	err := e.c.FindOne(ctx, bson.M{"_id": m.Key}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Result{}, ErrNotFound
	}
	if err != nil {
		return Result{}, err
	}
	return d.verify(m)
}

func (e *Evidence) prepare(ctx context.Context, m Match) error {
	closed := false
	_, err := e.c.InsertOne(ctx, document{ID: m.Key, Terms: m.Terms, Version: m.Version, Closed: &closed})
	if err == nil {
		return nil
	}
	_, readErr := e.read(ctx, m)
	if readErr == nil {
		return ErrPending
	}
	if errors.Is(readErr, ErrPending) {
		return nil
	}
	return errors.Join(err, readErr)
}

// Terms includes the complete registered token. No upsert, reopening or
// replacement of the authority is allowed after creation.
func (e *Evidence) seal(ctx context.Context, m Match, winner int64) error {
	filter := openDocument(m)
	change := bson.M{"$inc": bson.M{"version": 1}, "$set": bson.M{"closed": true, "winner": winner, "digest": m.digest(winner)}}
	res, err := e.c.UpdateOne(ctx, filter, change)
	if err == nil && res.ModifiedCount == 1 {
		return nil
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	r, readErr := e.read(check, m)
	if errors.Is(readErr, ErrCancelled) {
		return ErrCancelled
	}
	if readErr != nil {
		return errors.Join(ErrPending, err, readErr)
	}
	if r.Winner != winner {
		return ErrConflict
	}
	return nil
}

func openDocument(m Match) bson.M {
	return bson.M{"_id": m.Key, "terms": m.Terms, "version": m.Version, "closed": false,
		"winner": bson.M{"$exists": false}, "digest": bson.M{"$exists": false}, "revoked": bson.M{"$exists": false}}
}

// A tombstone also fences a delayed first insert. A seal that already won
// stays immutable, but cannot authorize a credit once SQL is revoking.
func (e *Evidence) revoke(ctx context.Context, m Match) error {
	change := bson.M{"$inc": bson.M{"version": 1}, "$set": bson.M{"closed": true, "revoked": true}}
	_, err := e.c.UpdateOne(ctx, openDocument(m), change, options.UpdateOne().SetUpsert(true))
	if err == nil {
		return nil
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	m.State = Pending
	_, readErr := e.read(check, m)
	if readErr == nil || errors.Is(readErr, ErrCancelled) {
		return nil
	}
	return errors.Join(ErrPending, err, readErr)
}
