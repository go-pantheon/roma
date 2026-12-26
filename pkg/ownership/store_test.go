package ownership

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type testNode struct {
	stopped    atomic.Bool
	otherAlive bool
	outage     bool
}

func (n *testNode) BootID() string { return "local" }
func (n *testNode) Valid() bool    { return !n.stopped.Load() }
func (n *testNode) Retire()        { n.stopped.Store(true) }
func (n *testNode) Alive(_ context.Context, id string) (bool, error) {
	if n.outage {
		return false, context.DeadlineExceeded
	}
	return id == n.BootID() || n.otherAlive, nil
}

type script struct {
	load  func(int64) (bson.Raw, error)
	apply func(*operation) (bson.Raw, error)
}

func (f script) read(_ context.Context, id int64) (bson.Raw, error)      { return f.load(id) }
func (f script) write(_ context.Context, o *operation) (bson.Raw, error) { return f.apply(o) }

func fixture(db backend) *Store {
	return &Store{node: &testNode{}, key: "id", db: db, budget: resolveLimit}
}

func document(t *testing.T, id int64, r record) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(bson.M{"id": id, "version": r.version, "closed": r.closed, "ownership": bson.M{
		"epoch": r.token.Epoch, "boot": r.token.BootID, "activation": r.token.ActivationID, "change": r.change, "commit": r.commit, "digest": r.digest,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestActivationGuards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, owner    string
		closed, outage bool
		want           error
	}{
		{"same boot", "local", false, false, &OwnedError{}},
		{"other boot", "live", false, false, &OwnedError{}},
		{"closed", "live", true, false, ErrClosed},
		{"etcd unavailable", "", false, true, context.DeadlineExceeded},
		{"cannot create", "", false, false, ErrMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := record{token: Token{Epoch: 3, BootID: tc.owner}, change: "change"}
			if tc.owner != "" {
				r.token.ActivationID = r.change
			}
			r.closed = tc.closed
			s := fixture(script{load: func(id int64) (bson.Raw, error) {
				if errors.Is(tc.want, ErrMissing) {
					return nil, ErrMissing
				}
				return document(t, id, r), nil
			}})
			s.node = &testNode{otherAlive: true, outage: tc.outage}
			got, raw, err := s.Acquire(t.Context(), 23, nil)
			if got != (Token{}) || err == nil {
				t.Fatal("unexpected activation")
			}
			var owned *OwnedError
			if errors.As(tc.want, &owned) {
				if !errors.As(err, &owned) || owned.BootID != tc.owner {
					t.Fatalf("wrong redirect %v", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("got %v", err)
			}
			if tc.closed && !raw.Lookup("closed").Boolean() {
				t.Fatal("missing tombstone")
			}
		})
	}
}

func TestLostResponses(t *testing.T) {
	t.Parallel()
	var raw bson.Raw
	var writes, reads int
	db := script{load: func(_ int64) (bson.Raw, error) {
		reads++
		if raw == nil {
			return nil, ErrMissing
		}
		return raw, nil
	}, apply: func(o *operation) (bson.Raw, error) {
		writes++
		if writes == 1 {
			raw = o.data
		} else {
			r, err := decode(raw, "id", o.id)
			if err != nil {
				t.Fatal(err)
			}
			switch writes {
			case 2:
				r.version++
				r.commit = o.receipt
				r.digest = o.digest
			case 3:
				r.token = Token{Epoch: 1}
				r.change = o.receipt
			case 4:
				r.token = o.after
				r.change = o.receipt
			default:
				t.Fatal("replayed write")
			}
			raw = document(t, o.id, r)
		}
		return nil, context.DeadlineExceeded
	}}
	s := fixture(db)
	ctx := t.Context()
	create := bson.M{"version": int64(7), "sid": "initial"}
	a, doc, err := s.Acquire(ctx, 17, create)
	if err != nil || a.Epoch != 1 || !s.Valid(a) || doc.Lookup("sid").StringValue() != "initial" || len(create) != 2 {
		t.Fatal("lost create", err)
	}
	if err = s.Save(ctx, 17, a, 7, bson.M{"sid": "new"}); err != nil || !s.Valid(a) {
		t.Fatal("lost save", err)
	}
	if err = s.Release(ctx, 17, a, 8); err != nil || s.Valid(a) {
		t.Fatal("lost release", err)
	}
	b, doc, err := s.Acquire(ctx, 17, create)
	if err != nil || b.Epoch != 2 || b.ActivationID == a.ActivationID || doc.Lookup("version").Int64() != 8 {
		t.Fatal("lost takeover", err)
	}
	if err = s.Save(ctx, 17, a, 8, bson.M{}); !errors.Is(err, ErrFenced) {
		t.Fatal("stale activation")
	}
	if err = s.Release(ctx, 18, b, 8); !errors.Is(err, ErrFenced) {
		t.Fatal("wrong key")
	}
	if writes != 4 || reads != 6 {
		t.Fatalf("writes %d reads %d", writes, reads)
	}
}

func TestUnknownFreezesOnlyPendingKey(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := Token{1, "local", "a"}
		b := Token{1, "local", "b"}
		old := document(t, 17, record{token: a, version: 7, change: "a", commit: "save", digest: strings.Repeat("a", 64)})
		var writes atomic.Int32
		s := fixture(script{load: func(_ int64) (bson.Raw, error) { return old, nil }, apply: func(o *operation) (bson.Raw, error) {
			writes.Add(1)
			if o.id == 18 {
				return nil, nil
			}
			return nil, context.DeadlineExceeded
		}})
		s.active.Store(a, int64(17))
		s.active.Store(b, int64(18))
		ctx := t.Context()
		done := make(chan error, 1)
		go func() { done <- s.Save(ctx, 17, a, 7, bson.M{"sid": "new"}) }()
		synctest.Wait()
		if s.Valid(a) || !s.Valid(b) {
			t.Fatal("incorrect freeze scope")
		}
		if _, _, err := s.Acquire(ctx, 17, nil); !errors.Is(err, ErrUnknown) {
			t.Fatal("reactivation while unknown")
		}
		if err := s.Release(ctx, 17, a, 7); !errors.Is(err, ErrUnknown) {
			t.Fatal("release while unknown")
		}
		if err := s.Save(ctx, 18, b, 7, bson.M{}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrUnknown) || s.node.Valid() || writes.Load() != 2 {
			t.Fatal("unknown did not retire boot", err)
		}
	})
}

func TestReceiptEvidence(t *testing.T) {
	t.Parallel()
	a := Token{2, "local", "active"}
	o := operation{before: a, after: a, version: 4, receipt: "op", digest: "hash"}
	r := record{token: a, version: 5, commit: "op", digest: "hash"}
	if o.outcome(r) != nil {
		t.Fatal("valid proof rejected")
	}
	for _, mutate := range []func(*record){
		func(r *record) { r.version-- }, func(r *record) { r.commit = "other" }, func(r *record) { r.digest = "other" },
	} {
		stale := r
		mutate(&stale)
		if !errors.Is(o.outcome(stale), ErrUnknown) {
			t.Fatal("accepted incomplete proof")
		}
	}
	r.token.ActivationID = "other"
	if !errors.Is(o.outcome(r), ErrFenced) {
		t.Fatal("wrong activation")
	}
	o.after = Token{Epoch: 2}
	if !errors.Is(o.outcome(record{token: o.after, change: "other", version: 4}), ErrUnknown) {
		t.Fatal("wrong release receipt")
	}
}

func TestMongoConditions(t *testing.T) {
	t.Parallel()
	old := Token{4, "old", "a"}
	for _, key := range []string{"id", "_id"} {
		expected := bson.M{key: int64(72), "ownership.epoch": int64(4), "ownership.boot": "old", "ownership.activation": "a", "closed": bson.M{"$ne": true}}
		o := operation{id: 72, before: old, after: Token{5, "local", "b"}, version: 44, receipt: "b"}
		q, u := o.mutation(key)
		if !reflect.DeepEqual(q, expected) || !reflect.DeepEqual(u, bson.M{"$inc": bson.M{"ownership.epoch": int64(1)}, "$set": bson.M{"ownership.boot": "local", "ownership.activation": "b", "ownership.change": "b"}}) {
			t.Fatalf("unsafe takeover %v %v", q, u)
		}
		expected["version"] = int64(44)
		o.after = old
		if err := o.snapshot(bson.M{"state": bson.M{"x": int64(3)}}); err != nil {
			t.Fatal(err)
		}
		q, u = o.mutation(key)
		if !reflect.DeepEqual(q, expected) || !reflect.DeepEqual(u["$inc"], bson.M{"version": int64(1)}) || o.data.Lookup("state", "x").Int64() != 3 {
			t.Fatal("unsafe save")
		}
		delete(expected, "closed")
		o.after = Token{Epoch: 4}
		q, u = o.mutation(key)
		if !reflect.DeepEqual(q, expected) || len(u) != 1 || u["$set"].(bson.M)["ownership.boot"] != "" {
			t.Fatal("unsafe release")
		}
	}
}

func TestReservedFieldsAndMigration(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"id", "_id", "version", "ownership", "ownership.epoch", "$inc", "version.x", "bad\x00field"} {
		if validFields(bson.M{field: 1}, false) {
			t.Errorf("accepted %q", field)
		}
	}
	o := operation{id: 3, after: Token{1, "me", "a"}, receipt: "a"}
	for _, m := range []bson.M{{"id": 4, "version": 1}, {"version": 1, "ownership": bson.M{}}, {"version": 1, "closed": true}, {}} {
		if err := o.insert("id", m); err == nil {
			t.Error("bad create accepted")
		}
	}
	raw, err := bson.Marshal(bson.M{"id": 3, "version": 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decode(raw, "id", 3); err == nil {
		t.Fatal("legacy row accepted")
	}
}

func BenchmarkStoreValid(b *testing.B) {
	s := fixture(nil)
	s.node = &boot{deadline: time.Now().Add(time.Hour)}
	a := Token{2, "local", "a"}
	s.active.Store(a, int64(72))
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if !s.Valid(a) {
				b.Error("lost activation")
			}
		}
	})
}

func BenchmarkSavePreparation(b *testing.B) {
	set := bson.M{"state": make([]byte, 4096), "sid": "session"}
	b.ReportAllocs()
	for b.Loop() {
		o := operation{receipt: "operation"}
		if err := o.snapshot(set); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRetirementBeforePublish(t *testing.T) {
	t.Parallel()
	n := &testNode{}
	s := fixture(script{
		load:  func(int64) (bson.Raw, error) { return nil, ErrMissing },
		apply: func(o *operation) (bson.Raw, error) { n.outage = true; return o.data, nil },
	})
	s.node = n
	token, _, err := s.Acquire(t.Context(), 17, bson.M{"version": 1})
	if !errors.Is(err, ErrFenced) || token != (Token{}) || n.Valid() {
		t.Fatal("published without final qualification")
	}
}

type checkingNode struct {
	testNode
	checks  int
	bounded bool
}

func (n *checkingNode) Alive(ctx context.Context, id string) (bool, error) {
	n.checks++
	_, n.bounded = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return n.testNode.Alive(ctx, id)
}

func TestCanceledTakeover(t *testing.T) {
	t.Parallel()
	t.Run("confirmed", func(t *testing.T) {
		t.Parallel()
		checkCanceledTakeover(t, false)
	})
	t.Run("lost responses", func(t *testing.T) {
		t.Parallel()
		checkCanceledTakeover(t, true)
	})
}

func checkCanceledTakeover(t *testing.T, lost bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := &checkingNode{}
	neighbor := Token{1, "local", "neighbor"}
	row := record{token: Token{4, "gone", "prior"}, version: 7, change: "prior", commit: "previous", digest: strings.Repeat("a", 64)}
	var winner Token
	var writes int
	s := fixture(script{
		load: func(id int64) (bson.Raw, error) { return document(t, id, row), nil },
		apply: func(o *operation) (bson.Raw, error) {
			if o.id == 18 && o.before == neighbor && o.after == neighbor {
				return nil, nil
			}
			writes++
			switch writes {
			case 1:
				winner = o.after
				// The old owner committed once between the cold read and takeover.
				row = record{token: winner, version: 8, change: o.receipt, commit: "latest", digest: strings.Repeat("b", 64)}
				cancel()
			case 2:
				if o.id != 17 || o.before != winner || o.version != 8 || o.after != (Token{Epoch: 5}) || o.receipt == row.change {
					t.Fatalf("wrong release: %+v", o)
				}
				row.token, row.change = o.after, o.receipt
			default:
				t.Fatal("replayed operation")
			}
			if lost {
				return nil, context.DeadlineExceeded
			}
			return document(t, o.id, row), nil
		},
	})
	s.node = n
	s.active.Store(neighbor, int64(18))
	token, raw, err := s.Acquire(ctx, 17, nil)
	if !errors.Is(err, context.Canceled) || token != (Token{}) || raw != nil || s.Valid(winner) {
		t.Errorf("canceled activation: err=%v token=%v", err, token)
	}
	if writes != 2 || row.token.BootID != "" || n.checks != 3 || !n.bounded {
		t.Errorf("writes=%d owner=%q checks=%d bounded=%v", writes, row.token.BootID, n.checks, n.bounded)
	}
	if !s.Valid(neighbor) {
		t.Fatal("tunnel cancellation retired neighbor")
	}
	if err = s.Save(t.Context(), 18, neighbor, 3, bson.M{"sid": "still active"}); err != nil {
		t.Fatal(err)
	}
}

func TestCanceledCreateUnknownRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var row bson.Raw
		writes := 0
		s := fixture(script{
			load: func(int64) (bson.Raw, error) {
				if row == nil {
					return nil, ErrMissing
				}
				return row, nil
			},
			apply: func(o *operation) (bson.Raw, error) {
				writes++
				if writes == 1 {
					row = o.data
					cancel()
					return row, nil
				}
				return nil, context.DeadlineExceeded
			},
		})
		done := make(chan error, 1)
		go func() { _, _, err := s.Acquire(ctx, 17, bson.M{"version": int64(0)}); done <- err }()
		synctest.Wait()
		if _, _, err := s.Acquire(t.Context(), 17, nil); !errors.Is(err, ErrUnknown) {
			t.Fatalf("unconfirmed release allowed reactivation: %v", err)
		}
		if err := <-done; !errors.Is(err, ErrUnknown) || s.node.Valid() || writes != 2 {
			t.Fatalf("unresolved release: err=%v valid=%v writes=%d", err, s.node.Valid(), writes)
		}
	})
}
