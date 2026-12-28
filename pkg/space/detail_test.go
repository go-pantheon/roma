package space

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
)

func detailFixture(t *testing.T, report func(int64, error)) (*Runtime, *Activation, *memory) {
	t.Helper()
	if report == nil {
		report = func(_ int64, err error) { t.Error(err) }
	}
	ctx := t.Context()
	m := new(memory)
	r := NewRuntime(m, report)
	a := mustBind(t, r, 42)
	cmds := []Command{
		{ID: 42, Actor: 1, Kind: 2, Action: Create},
		{ID: 42, Actor: 2, Action: Request},
		{ID: 42, Actor: 1, Target: 2, Action: Approve},
		{ID: 42, Actor: 3, Action: Request},
		{ID: 42, Actor: 1, Target: 3, Action: Approve},
		{ID: 42, Actor: 10, Action: Request},
		{ID: 42, Actor: 11, Action: Request},
		{ID: 42, Actor: 1, Target: 20, Action: Invite},
		{ID: 42, Actor: 1, Target: 21, Action: Invite},
	}
	for i, cmd := range cmds {
		if _, err := r.Execute(ctx, a, cmd, int64(100+i)); err != nil {
			t.Fatalf("setup cmd %d: %v", i, err)
		}
	}
	return r, a, m
}

func detailSampleState() State {
	members := make([]Member, 64)
	requests := make([]int64, 64)
	invitees := make([]int64, 64)
	for i := range 64 {
		members[i] = Member{UID: int64(i + 1), JoinedAt: int64(100 + i)}
		requests[i] = int64(1001 + i)
		invitees[i] = int64(2001 + i)
	}
	return State{
		ID:        42,
		Kind:      2,
		Owner:     1,
		CreatedAt: 100,
		Version:   5,
		Members:   members,
		Requests:  requests,
		Invitees:  invitees,
	}
}

func assertStateLists(t *testing.T, label string, got State, members []Member, requests, invitees []int64) {
	t.Helper()
	if !slices.Equal(got.Members, members) || (members == nil) != (got.Members == nil) {
		t.Fatalf("%s members = %+v, want %+v", label, got.Members, members)
	}
	if !slices.Equal(got.Requests, requests) || (requests == nil) != (got.Requests == nil) {
		t.Fatalf("%s requests = %+v, want %+v", label, got.Requests, requests)
	}
	if !slices.Equal(got.Invitees, invitees) || (invitees == nil) != (got.Invitees == nil) {
		t.Fatalf("%s invitees = %+v, want %+v", label, got.Invitees, invitees)
	}
}

func TestLoadDetailProjectionAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, a, _ := detailFixture(t, nil)

	wantMembers := []Member{{UID: 1, JoinedAt: 100}, {UID: 2, JoinedAt: 102}, {UID: 3, JoinedAt: 104}}
	wantRequests := []int64{10, 11}
	wantInvitees := []int64{20, 21}

	owner, err := r.LoadDetail(ctx, a, 1)
	if err != nil {
		t.Fatalf("owner detail: %v", err)
	}
	if owner.ID != 42 || owner.Kind != 2 || owner.Owner != 1 || owner.CreatedAt != 100 || owner.Closed {
		t.Fatalf("unexpected owner scalars: %+v", owner)
	}
	assertStateLists(t, "owner", owner, wantMembers, wantRequests, wantInvitees)

	// Mutate every returned slice to verify resident state isolation.
	owner.Members[0].UID = 999
	owner.Requests[0] = 999
	owner.Invitees[0] = 999
	owner.Members = append(owner.Members, Member{UID: 777, JoinedAt: 777})
	owner.Requests = append(owner.Requests, 777)
	owner.Invitees = append(owner.Invitees, 777)
	if len(owner.Members) != 4 || len(owner.Requests) != 3 || len(owner.Invitees) != 3 {
		t.Fatalf("unexpected mutated lengths: %+v", owner)
	}

	member, err := r.LoadDetail(ctx, a, 2)
	if err != nil {
		t.Fatalf("member detail: %v", err)
	}
	assertStateLists(t, "member", member, wantMembers, nil, nil)
	member.Members[0].UID = 888

	visitor, err := r.LoadDetail(ctx, a, 99)
	if err != nil {
		t.Fatalf("visitor detail: %v", err)
	}
	if visitor.ID != 42 || visitor.Owner != 1 {
		t.Fatalf("unexpected visitor scalars: %+v", visitor)
	}
	assertStateLists(t, "visitor", visitor, nil, nil, nil)

	full, err := r.Load(ctx, a)
	if err != nil {
		t.Fatalf("full load: %v", err)
	}
	assertStateLists(t, "full", full, wantMembers, wantRequests, wantInvitees)

	if err := r.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestLoadDetailOwnerNotMember(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := &memory{value: State{
		ID:        43,
		Kind:      2,
		Owner:     1,
		CreatedAt: 100,
		Version:   1,
		Members:   []Member{{UID: 2, JoinedAt: 101}},
		Requests:  []int64{10},
		Invitees:  []int64{20},
	}}
	r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
	a := mustBind(t, r, 43)

	ownerOut, err := r.LoadDetail(ctx, a, 1)
	if err != nil {
		t.Fatalf("non-member owner detail: %v", err)
	}
	assertStateLists(t, "non-member owner", ownerOut, nil, []int64{10}, []int64{20})

	ownerOut.Requests[0] = 555
	ownerOut.Invitees[0] = 666
	full, err := r.Load(ctx, a)
	if err != nil {
		t.Fatalf("full load: %v", err)
	}
	assertStateLists(t, "full after non-member owner", full, []Member{{UID: 2, JoinedAt: 101}}, []int64{10}, []int64{20})

	if err := r.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestLoadDetailClosedAndUncommitted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, a, _ := detailFixture(t, nil)

	if _, err := r.Execute(ctx, a, Command{ID: 42, Actor: 1, Action: Close}, 200); err != nil {
		t.Fatalf("close: %v", err)
	}
	closedState, err := r.LoadDetail(ctx, a, 1)
	if err != nil || !closedState.Closed {
		t.Fatalf("closed LoadDetail = (%+v, %v), want Closed=true and nil err", closedState, err)
	}

	rPending := NewRuntime(new(memory), func(_ int64, err error) { t.Error(err) })
	aPending := mustBind(t, rPending, 44)
	if _, err := rPending.LoadDetail(ctx, aPending, 1); !errors.Is(err, ErrMissing) {
		t.Fatalf("uncommitted reservation: got %v, want ErrMissing", err)
	}

	for _, rt := range []*Runtime{r, rPending} {
		if err := rt.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
	}
}

func TestLoadDetailInvalidUIDRejectedBeforeEnqueue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		m := &memory{value: New(42, 1, 2, 100)}
		r, a := dueRead(t, m)

		hold := make(chan struct{})
		release := sync.OnceFunc(func() { close(hold) })
		defer release()
		blocked := make(chan error, 1)
		go func() {
			blocked <- r.group.Do(ctx, roomAddress(a.id), func() error {
				<-hold
				return nil
			})
		}()
		synctest.Wait()

		a.readers.Store(actorDepth - 1)
		for _, badUID := range []int64{0, -1, -99} {
			got, err := r.LoadDetail(ctx, a, badUID)
			if !errors.Is(err, ErrInvalid) || got.ID != 0 {
				t.Fatalf("uid=%d: got (%+v, %v), want ErrInvalid", badUID, got, err)
			}
		}
		if a.readers.Load() != actorDepth-1 || m.writes != 0 {
			t.Fatalf("invalid uid touched admission or checkpoint: readers=%d writes=%d", a.readers.Load(), m.writes)
		}
		if _, err := r.LoadDetail(ctx, nil, 0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("nil activation with invalid uid: got %v, want ErrInvalid", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.LoadDetail(canceled, a, -1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("canceled ctx with invalid uid: got %v, want ErrInvalid", err)
		}

		a.readers.Store(0)
		release()
		if err := <-blocked; err != nil {
			t.Fatalf("blocker: %v", err)
		}
		got, err := r.LoadDetail(ctx, a, 2)
		if err != nil || m.writes != 1 || got.ID != 42 {
			t.Fatalf("valid LoadDetail after unblock = (%+v, %v), writes=%d", got, err, m.writes)
		}
		assertStateLists(t, "visitor after due checkpoint", got, nil, nil, nil)
		if err := r.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
	})
}

func TestLoadDetailCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		r, a, _ := detailFixture(t, nil)

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.LoadDetail(canceled, a, 2); !errors.Is(err, context.Canceled) || a.readers.Load() != 0 {
			t.Fatalf("pre-canceled: err=%v readers=%d", err, a.readers.Load())
		}

		hold := make(chan struct{})
		release := sync.OnceFunc(func() { close(hold) })
		defer release()
		blocker := make(chan error, 1)
		go func() {
			blocker <- r.group.Do(ctx, roomAddress(a.id), func() error {
				<-hold
				return nil
			})
		}()
		synctest.Wait()

		qctx, qcancel := context.WithCancel(ctx)
		qres := make(chan error, 1)
		go func() {
			_, err := r.LoadDetail(qctx, a, 2)
			qres <- err
		}()
		expectQueued(t, qres)
		qcancel()
		if err := <-qres; !errors.Is(err, context.Canceled) {
			t.Fatalf("queued cancel: got %v, want context.Canceled", err)
		}
		release()
		if err := <-blocker; err != nil {
			t.Fatalf("blocker: %v", err)
		}
		if a.readers.Load() != 0 {
			t.Fatalf("readers leaked after cancel: %d", a.readers.Load())
		}
		if err := r.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
	})
}

func TestLoadDetailFencingPriority(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var reportedID int64
		var reportedErr error
		var reports int
		r, a, m := detailFixture(t, func(id int64, err error) {
			reportedID, reportedErr = id, err
			reports++
		})

		if _, err := r.LoadDetail(ctx, nil, 1); !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("nil activation: got %v, want ErrFenced", err)
		}

		a.readers.Store(actorDepth - 1)
		if _, err := r.LoadDetail(ctx, a, 2); !errors.Is(err, ErrReadBusy) || errors.Is(err, actor.ErrBusy) {
			t.Fatalf("saturated valid activation: got %v, want ErrReadBusy", err)
		}
		m.Lock()
		m.token = ownership.Token{}
		m.Unlock()
		if _, err := r.LoadDetail(ctx, a, 2); !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("saturated fenced activation: got %v, want ErrFenced", err)
		}
		a.readers.Store(0)
		if _, err := r.LoadDetail(ctx, a, 2); !errors.Is(err, ownership.ErrFenced) || a.readers.Load() != 0 {
			t.Fatalf("fenced activation: err=%v readers=%d", err, a.readers.Load())
		}
		if err := r.Stop(ctx); !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("stop fenced runtime: got %v, want ErrFenced", err)
		}
		if reports != 1 || reportedID != 42 || !errors.Is(reportedErr, ownership.ErrFenced) {
			t.Fatalf("stop report = (count=%d, id=%d, err=%v), want (1, 42, ErrFenced)", reports, reportedID, reportedErr)
		}
	})
}

type postFenceStore struct {
	*memory
	validCalls atomic.Int32
	failAt     atomic.Int32
}

func (s *postFenceStore) Valid(t ownership.Token) bool {
	if target := s.failAt.Load(); target > 0 && s.validCalls.Add(1) >= target {
		return false
	}
	return s.memory.Valid(t)
}

func TestLoadAndLoadDetailPostFenceSemantics(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, detail := range []bool{false, true} {
		ps := &postFenceStore{memory: &memory{value: State{
			ID:        42,
			Kind:      2,
			Owner:     1,
			CreatedAt: 100,
			Version:   1,
			Members:   []Member{{UID: 1, JoinedAt: 100}, {UID: 2, JoinedAt: 101}},
			Requests:  []int64{10},
			Invitees:  []int64{20},
		}}}
		pr := NewRuntime(ps, func(_ int64, err error) { t.Error(err) })
		pa := mustBind(t, pr, 42)
		ps.validCalls.Store(0)
		// Call 1 is pre-check Valid(a) inside r.run; call 2 is post-check Valid(a).
		ps.failAt.Store(2)

		var got State
		var err error
		if detail {
			got, err = pr.LoadDetail(ctx, pa, 2)
		} else {
			got, err = pr.Load(ctx, pa)
		}
		if !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("detail=%v post-fence err = %v, want ErrFenced", detail, err)
		}
		if got.ID != 42 || pa.readers.Load() != 0 {
			t.Fatalf("detail=%v post-fence id=%d readers=%d", detail, got.ID, pa.readers.Load())
		}
		if detail {
			assertStateLists(t, "detail post-fence", got, []Member{{UID: 1, JoinedAt: 100}, {UID: 2, JoinedAt: 101}}, nil, nil)
		} else {
			assertStateLists(t, "load post-fence", got, []Member{{UID: 1, JoinedAt: 100}, {UID: 2, JoinedAt: 101}}, []int64{10}, []int64{20})
		}
		ps.failAt.Store(0)
		if err := pr.Stop(ctx); err != nil {
			t.Fatalf("stop post-fence runtime: %v", err)
		}
	}
}

func assertDetailProjectionAllocs(b *testing.B, sample, nonMemberOwner State) {
	b.Helper()
	var sink State
	fullAllocs := testing.AllocsPerRun(100, func() {
		sink = sample.clone()
	})
	ownerAllocs := testing.AllocsPerRun(100, func() {
		sink = sample.projectDetail(1).clone()
	})
	memberAllocs := testing.AllocsPerRun(100, func() {
		sink = sample.projectDetail(2).clone()
	})
	ownerNonMemberAllocs := testing.AllocsPerRun(100, func() {
		sink = nonMemberOwner.projectDetail(9999).clone()
	})
	visitorAllocs := testing.AllocsPerRun(100, func() {
		sink = sample.projectDetail(9999).clone()
	})
	if sink.ID != 42 {
		b.Fatal("unexpected sink")
	}
	if ownerAllocs != fullAllocs || memberAllocs >= fullAllocs || ownerNonMemberAllocs >= fullAllocs || visitorAllocs != 0 || visitorAllocs >= memberAllocs {
		b.Fatalf("unexpected alloc profile: full=%v owner=%v member=%v ownerNonMember=%v visitor=%v",
			fullAllocs, ownerAllocs, memberAllocs, ownerNonMemberAllocs, visitorAllocs)
	}
}

// BenchmarkDetailSnapshotProjection compares pure in-memory clone vs projected
// clone allocations on equivalent samples. The controller runs this benchmark
// dedicatedly (no parallel test execution) so assertDetailProjectionAllocs runs safely.
func BenchmarkDetailSnapshotProjection(b *testing.B) {
	sample := detailSampleState()
	nonMemberOwner := detailSampleState()
	nonMemberOwner.Owner = 9999
	assertDetailProjectionAllocs(b, sample, nonMemberOwner)

	cases := []struct {
		name string
		fn   func() State
	}{
		{name: "full_clone", fn: sample.clone},
		{name: "project_owner", fn: func() State { return sample.projectDetail(1).clone() }},
		{name: "project_member", fn: func() State { return sample.projectDetail(2).clone() }},
		{name: "project_visitor", fn: func() State { return sample.projectDetail(9999).clone() }},
		{name: "project_owner_nonmember", fn: func() State { return nonMemberOwner.projectDetail(9999).clone() }},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var sink State
			b.ReportAllocs()
			for b.Loop() {
				sink = tc.fn()
			}
			if sink.ID != 42 {
				b.Fatalf("unexpected sink: %+v", sink)
			}
		})
	}
}
