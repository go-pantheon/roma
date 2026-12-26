package gate_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const total = 100

type releaseGate struct {
	space.Store
	entered chan int64
	proceed chan struct{}
	once    sync.Once
}

func (g *releaseGate) Release(ctx context.Context, id int64, token ownership.Token, v int64) error {
	g.once.Do(func() {
		g.entered <- id
		select {
		case <-ctx.Done():
		case <-g.proceed:
		}
	})
	return g.Store.Release(ctx, id, token, v)
}

// Each cohort owns one independently drainable runtime, sharing the boot
// and store of its generation. Adjacent cohorts keep their bindings.
type cohort struct {
	node       *generation
	rt         *space.Runtime
	gate       *releaseGate
	start, end int64
}

func startGroup(t *testing.T, node *generation, start, end int64) *cohort {
	gate := &releaseGate{Store: node.store, entered: make(chan int64, 1), proceed: make(chan struct{})}
	rt := space.NewRuntime(gate, func(id int64, err error) { t.Errorf("room %d: %v", id, err) })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); rt.Watch(ctx, node.Node) }()
	t.Cleanup(func() {
		cancel()
		<-done
		select {
		case <-gate.proceed:
		default:
			close(gate.proceed)
		}
		require.NoError(t, rt.Stop(context.Background()))
	})
	return &cohort{node, rt, gate, start, end}
}

type room struct {
	group  *cohort
	active *space.Activation
	want   space.State
	last   row
}

type fleet struct {
	*lab
	old, next *generation
	keys      [total + 1]room
}

func parallel(start, end int64, fn func(int64) error) error {
	var group errgroup.Group
	group.SetLimit(8)
	for id := start; id <= end; id++ {
		group.Go(func() error {
			if err := fn(id); err != nil {
				return fmt.Errorf("room %d: %w", id, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func (f *fleet) open(ctx context.Context, g *cohort, create bool) error {
	return parallel(g.start, g.end, func(id int64) error {
		a, err := g.rt.Bind(ctx, id, create)
		if err != nil {
			return err
		}
		r := &f.keys[id]
		if create {
			r.want = space.New(id, 1000+id, 2, 1700000000+id)
			c := space.Command{ID: id, Actor: r.want.Owner, Kind: r.want.Kind, Action: space.Create}
			got, e := g.rt.Execute(ctx, a, c, r.want.CreatedAt)
			if e != nil {
				return e
			}
			if !reflect.DeepEqual(got, r.want) {
				return errors.New("create mismatch")
			}
		}
		r.active, r.group = a, g
		return r.load(ctx)
	})
}

func (r *room) load(ctx context.Context) error {
	s, err := r.group.rt.Load(ctx, r.active)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(s, r.want) {
		return fmt.Errorf("state mismatch: got %+v want %+v", s, r.want)
	}
	return nil
}

func validRow(current row, want space.State, token ownership.Token) bool {
	return reflect.DeepEqual(current.State, want) && current.token() == token &&
		token.Epoch > 0 && token.BootID != "" && token.ActivationID != "" &&
		current.Meta.Change == token.ActivationID && current.Meta.Commit != "" && current.Meta.Digest != ""
}

func TestOracle(t *testing.T) {
	t.Parallel()
	want := space.New(1, 1001, 2, 1700000001)
	want.Version = 2
	want.Requests = []int64{2001}
	token := ownership.Token{Epoch: 2, BootID: "new", ActivationID: "bound"}
	x := row{State: want}
	x.Meta.Epoch, x.Meta.Boot, x.Meta.Activation, x.Meta.Change = 2, "new", "bound", "bound"
	x.Meta.Commit, x.Meta.Digest = "commit", "digest"
	require.True(t, validRow(x, want, token))
	for _, mutate := range []func(*row){
		func(r *row) { r.Meta.Boot = "old" },
		func(r *row) { r.Meta.Epoch-- },
		func(r *row) { r.Meta.Activation = "stale" },
		func(r *row) { r.Version++ },
		func(r *row) { r.Requests = nil },
		func(r *row) { r.ID++ },
		func(r *row) { r.Meta.Commit = "" },
	} {
		bad := x
		mutate(&bad)
		require.False(t, validRow(bad, want, token))
	}
	t.Log("oracle valid=1 mutations_rejected=7")
}

func (f *fleet) verify(t *testing.T, id int64) row {
	t.Helper()
	r := &f.keys[id]
	raw := f.read(t, id)
	require.True(t, validRow(raw, r.want, r.active.Token()), "id=%d actual=%+v expected=%+v", id, raw, r.want)
	require.Equal(t, r.group.node.BootID(), raw.Meta.Boot)
	require.NoError(t, r.load(t.Context()))
	return raw
}

func (f *fleet) wave(t *testing.T, step int, percent int64) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, parallel(1, total, func(id int64) error {
		r := &f.keys[id]
		uid := int64(10000+step*100) + id
		if r.group.node.label == "D2-B" {
			uid += 10000
		}
		cmd := space.Command{ID: id, Actor: uid, Action: space.Request}
		s, err := r.group.rt.Execute(ctx, r.active, cmd, 1800000000+uid)
		if err != nil {
			return err
		}
		expected := int64(10000+step*100) + id
		if id <= percent {
			expected += 10000
		}
		r.want.Requests = append(r.want.Requests, expected)
		if !reflect.DeepEqual(s, r.want) {
			return errors.New("unexpected request reply")
		}
		r.want.Version++
		return nil
	}))
	deadline := time.Now().Add(8 * time.Second)
	var next int64
	for id := int64(1); id <= total; id++ {
		r := &f.keys[id]
		for f.read(t, id).Version < r.want.Version {
			require.True(t, time.Now().Before(deadline), "checkpoint timeout id=%d", id)
			time.Sleep(20 * time.Millisecond)
		}
		raw := f.verify(t, id)
		require.NotEqual(t, r.last.Meta.Commit, raw.Meta.Commit)
		require.NotEqual(t, r.last.Meta.Digest, raw.Meta.Digest)
		if raw.Meta.Boot == f.next.BootID() {
			next++
		}
		require.Equal(t, id <= percent, raw.Meta.Boot == f.next.BootID(), id)
		r.last = raw
	}
	require.Equal(t, percent, next)
	count, err := f.index.ZCard(ctx, "pantheon:rooms:"+f.db.Name()).Result()
	require.NoError(t, err)
	require.EqualValues(t, total, count)
	t.Logf("step=%d old=%d new=%d verified=100 version=%d receipts=100 projected=%d", step, total-next, next, step+2, count)
}

func (f *fleet) drain(t *testing.T, g *cohort, dest *generation) {
	t.Helper()
	ctx := t.Context()
	stopped := make(chan error, 1)
	go func() { stopped <- g.rt.Stop(ctx) }()
	joined := false
	defer func() {
		if !joined {
			close(g.gate.proceed)
			require.NoError(t, <-stopped)
		}
	}()
	select {
	case id := <-g.gate.entered:
		r := &f.keys[id]
		_, err := g.rt.Execute(ctx, r.active, space.Command{ID: id, Actor: 999999, Action: space.Request}, 1900000000)
		require.ErrorIs(t, err, actor.ErrStopped)
		if dest != nil {
			token, _, e := dest.store.Acquire(ctx, id, false)
			var held *ownership.OwnedError
			require.ErrorAs(t, e, &held)
			require.Equal(t, g.node.BootID(), held.BootID)
			require.Zero(t, token)
			neighbor := int64(1)
			if g.start == 1 {
				neighbor = total
			}
			require.NoError(t, f.keys[neighbor].load(ctx))
		}
	case err := <-stopped:
		joined = true
		t.Fatalf("missing drain barrier: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("release did not start")
	}
	close(g.gate.proceed)
	joined = true
	require.NoError(t, <-stopped)
	for id := g.start; id <= g.end; id++ {
		r := &f.keys[id]
		require.False(t, g.rt.Valid(r.active))
		now := f.read(t, id)
		require.Equal(t, r.want, now.State)
		require.Equal(t, ownership.Token{Epoch: r.last.Meta.Epoch}, now.token())
		require.Equal(t, r.last.Meta.Commit, now.Meta.Commit)
		require.Equal(t, r.last.Meta.Digest, now.Meta.Digest)
	}
}

func (f *fleet) move(t *testing.T, g *cohort, dest *generation) {
	t.Helper()
	ctx := t.Context()
	f.drain(t, g, dest)
	fresh := startGroup(t, dest, g.start, g.end)
	require.NoError(t, f.open(ctx, fresh, false))
	require.NoError(t, parallel(g.start, g.end, func(id int64) error {
		r := &f.keys[id]
		old := r.last.token()
		if err := g.node.store.Save(ctx, old, r.want); !errors.Is(err, ownership.ErrFenced) {
			return fmt.Errorf("old local save: %w", err)
		}
		if err := ownership.CanaryLateSave(ctx, f.rooms, id, old, r.want.Version); !errors.Is(err, ownership.ErrFenced) {
			return fmt.Errorf("late Mongo save: %w", err)
		}
		return nil
	}))
	for id := g.start; id <= g.end; id++ {
		r := &f.keys[id]
		now := f.verify(t, id)
		require.Equal(t, r.last.Meta.Epoch+1, now.Meta.Epoch)
		require.NotEqual(t, r.last.Meta.Activation, now.Meta.Activation)
		require.Equal(t, r.last.Meta.Commit, now.Meta.Commit)
		require.Equal(t, r.last.Meta.Digest, now.Meta.Digest)
		r.last = now
	}
	t.Logf("move=%d..%d from=%s to=%s drain_rejected=1 premature_claim_denied=1 released=%d late_local_and_mongo_rejected=%d inherited_version=%d",
		g.start, g.end, g.node.label, dest.label, g.end-g.start+1, g.end-g.start+1, f.keys[g.start].want.Version)
}

func TestCanary(t *testing.T) {
	t.Parallel()
	l := connectLab(t)
	l.prepare(t)
	f := &fleet{lab: l, old: l.start(t, "D2-A"), next: l.start(t, "D2-B")}
	require.NotEqual(t, f.old.BootID(), f.next.BootID())
	groups := make([]*cohort, 0, 4)
	start := int64(1)
	for _, end := range []int64{1, 10, 50, total} {
		g := startGroup(t, f.old, start, end)
		require.NoError(t, f.open(t.Context(), g, true))
		groups = append(groups, g)
		start = end + 1
	}
	for id := int64(1); id <= total; id++ {
		r := f.verify(t, id)
		require.EqualValues(t, 1, r.Meta.Epoch)
		f.keys[id].last = r
	}
	t.Log("baseline old=100 new=0 verified=100 epoch=1 version=1")
	targets := []int64{0, 1, 10, 50, 100}
	abortAt := int64(10)
	if os.Getenv("CANARY_MODE") == "short" {
		abortAt = 1
	}
	aborted := false
	step := 0
	for i := 0; i < len(targets); i++ {
		p := targets[i]
		moved := int64(0)
		for i, g := range groups {
			target := f.old
			if g.end <= p {
				target = f.next
			}
			if g.node != target {
				f.move(t, g, target)
				moved += g.end - g.start + 1
				groups[i] = f.keys[g.start].group
			}
		}
		for id := int64(1); id <= total; id++ {
			require.Equal(t, f.keys[id].last, f.verify(t, id))
		}
		t.Logf("target=%d moved=%d unchanged=%d", p, moved, total-moved)
		f.wave(t, step, p)
		step++
		if !aborted && p == abortAt {
			t.Logf("injected abort at %d%%; next target 0%%", p)
			aborted = true
			i = -1
			if abortAt == 1 {
				targets = targets[:1]
			}
		}
	}
	require.True(t, aborted)
	if os.Getenv("CANARY_MODE") == "full" {
		f.crashAndRecover(t)
	}
	for _, g := range groups {
		f.drain(t, g, nil)
	}
	t.Logf("drained=100 final_version=%d", step+1)
}
