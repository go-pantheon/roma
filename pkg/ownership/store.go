package ownership

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const resolveLimit = 5 * time.Second

// Store is shared for the lifetime of a collection and boot. The application
// serializes each entity's lifecycle, including activation and shutdown.
type Store struct {
	node    Node
	db      backend
	key     string
	budget  time.Duration
	active  sync.Map // Token -> id
	pending sync.Map // id -> *operation, retained through read-only recovery
}

func (s *Store) Valid(t Token) bool {
	_, ok := s.active.Load(t)
	return ok && s.node.Valid()
}

func (s *Store) begin(ctx context.Context, o *operation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.id <= 0 || (s.key != "id" && s.key != "_id") || mongo.SessionFromContext(ctx) != nil {
		return errInvalid
	}
	if !s.node.Valid() {
		return ErrFenced
	}
	if _, busy := s.pending.LoadOrStore(o.id, o); busy {
		return ErrUnknown
	}
	return nil
}

// Acquire returns a closed document with ErrClosed and no token. Existing
// business fields are never replaced, even on a concurrent first insert.
func (s *Store) Acquire(ctx context.Context, id int64, create bson.M) (Token, bson.Raw, error) {
	o := &operation{id: id, receipt: rand.Text()}
	if err := s.begin(ctx, o); err != nil {
		return Token{}, nil, err
	}
	defer s.pending.Delete(id)
	raw, err := s.db.read(ctx, id)
	switch {
	case errors.Is(err, ErrMissing) && create != nil:
		o.after = Token{1, s.node.BootID(), o.receipt}
		if err = o.insert(s.key, create); err != nil {
			return Token{}, nil, err
		}
	case err != nil:
		return Token{}, nil, err
	default:
		if err = s.candidate(ctx, o, raw); err != nil {
			return Token{}, raw, err
		}
	}
	// A released or absent record also requires a working registry.
	alive, err := s.node.Alive(ctx, o.after.BootID)
	if err != nil {
		return Token{}, nil, err
	}
	if !alive {
		return Token{}, nil, ErrFenced
	}
	raw, err = s.submit(ctx, o)
	if err != nil {
		return Token{}, raw, err
	}
	// The durable win outlives the requesting tunnel.
	independent := context.WithoutCancel(ctx)
	check, cancel := context.WithTimeout(independent, s.budget)
	alive, err = s.node.Alive(check, o.after.BootID)
	cancel()
	if err != nil || !alive || !s.node.Valid() {
		s.node.Retire()
		return Token{}, nil, ErrFenced
	}
	if canceled := ctx.Err(); canceled != nil {
		// Keep the key reserved until release is proven. A final old-owner
		// save may have advanced the version since the initial read.
		version, ok := number(raw.Lookup("version"))
		if !ok {
			s.node.Retire()
			return Token{}, nil, ErrFenced
		}
		release := releaseOperation(id, o.after, version)
		s.pending.Store(id, release)
		if _, err = s.submit(independent, release); err != nil {
			return Token{}, nil, err
		}
		return Token{}, nil, canceled
	}
	s.active.Store(o.after, id)
	return o.after, raw, nil
}

func (s *Store) candidate(ctx context.Context, o *operation, raw bson.Raw) error {
	r, err := decode(raw, s.key, o.id)
	if err != nil {
		return err
	}
	if r.closed {
		return ErrClosed
	}
	if r.token.Epoch == math.MaxInt64 {
		return errInvalid
	}
	old := r.token.BootID
	if old != "" {
		if old == s.node.BootID() {
			return &OwnedError{old}
		}
		alive, err := s.node.Alive(ctx, old)
		if err != nil {
			return err
		}
		if alive {
			return &OwnedError{old}
		}
	}
	o.before = r.token
	o.after = Token{r.token.Epoch + 1, s.node.BootID(), o.receipt}
	return nil
}

func (s *Store) Save(ctx context.Context, id int64, t Token, version int64, set bson.M) error {
	if version == math.MaxInt64 || set == nil {
		return errInvalid
	}
	o := &operation{id: id, before: t, after: t, version: version, receipt: rand.Text()}
	if err := o.snapshot(set); err != nil {
		return err
	}
	return s.commit(ctx, o)
}

func (s *Store) Release(ctx context.Context, id int64, t Token, version int64) error {
	return s.commit(ctx, releaseOperation(id, t, version))
}

func releaseOperation(id int64, t Token, version int64) *operation {
	return &operation{id: id, before: t, after: Token{Epoch: t.Epoch}, version: version, receipt: rand.Text()}
}

func (s *Store) commit(ctx context.Context, o *operation) error {
	if err := s.begin(ctx, o); err != nil {
		return err
	}
	defer s.pending.Delete(o.id)
	if id, ok := s.active.Load(o.before); !ok || id != o.id || o.version < 0 {
		return ErrFenced
	}
	_, err := s.submit(ctx, o)
	if err == nil && !s.node.Valid() {
		err = ErrFenced
	}
	if (err == nil && o.releasing()) || errors.Is(err, ErrFenced) || errors.Is(err, ErrClosed) {
		s.active.Delete(o.before)
	}
	return err
}

func (s *Store) submit(ctx context.Context, o *operation) (bson.Raw, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.node.Valid() {
		return nil, ErrFenced
	}
	write, cancel := context.WithTimeout(ctx, s.budget)
	raw, err := s.db.write(write, o)
	cancel()
	if err == nil && !o.acquiring() {
		return nil, nil
	}
	if err == nil {
		if r, e := decode(raw, s.key, o.id); e == nil && o.outcome(r) == nil {
			return raw, nil
		}
	}
	// Caller cancellation cannot erase an in-flight intent. Block all further
	// operations on this key until proof arrives or the boot is retired.
	s.active.Delete(o.before)
	raw, err = s.resolve(ctx, o)
	if err == nil && o.before == o.after {
		s.active.Store(o.after, o.id)
	}
	return raw, err
}

func (s *Store) resolve(parent context.Context, o *operation) (bson.Raw, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.budget)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for s.node.Valid() && ctx.Err() == nil {
		raw, err := s.db.read(ctx, o.id)
		if err == nil {
			r, e := decode(raw, s.key, o.id)
			if e == nil {
				result := o.outcome(r)
				if !errors.Is(result, ErrUnknown) {
					return raw, result
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	s.node.Retire()
	return nil, ErrUnknown
}

func (o *operation) outcome(r record) error {
	if o.acquiring() {
		if r.closed {
			return ErrClosed
		}
		if r.token == o.after && r.change == o.receipt && (o.before.Epoch != 0 || r.version == o.version) {
			return nil
		}
		// A stale majority view can predate even the expected generation.
		if r.token.Epoch == o.before.Epoch && o.before.BootID != "" && r.token.BootID == "" {
			// The former owner released first. Never switch to its new precondition.
			return ErrFenced
		}
		if r.token.Epoch < o.after.Epoch || r.token == o.after {
			return ErrUnknown
		}
		if r.token.BootID != "" {
			return &OwnedError{r.token.BootID}
		}
		return ErrFenced
	}
	if o.releasing() && r.token == o.after {
		if r.change == o.receipt && r.version == o.version {
			return nil
		}
		return ErrUnknown
	}
	if r.token.Epoch < o.before.Epoch {
		return ErrUnknown
	}
	if r.token != o.before {
		return ErrFenced
	}
	if !o.releasing() && r.version == o.version+1 && r.commit == o.receipt && r.digest == o.digest {
		return nil
	}
	if !o.releasing() && r.closed && r.version == o.version {
		return ErrClosed
	}
	return ErrUnknown
}
