package space

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/pkg/ownership"
)

type memory struct {
	sync.Mutex
	value            State
	fail             error
	generation       int64
	token            ownership.Token
	releases, writes int
	releaseError     error
}

func (m *memory) Acquire(_ context.Context, id int64, create bool) (ownership.Token, State, error) {
	m.Lock()
	defer m.Unlock()
	if m.value.ID != id {
		if !create {
			return ownership.Token{}, State{}, ownership.ErrMissing
		}
		m.value = State{ID: id}
	}
	if m.value.Closed {
		return ownership.Token{}, m.value, ownership.ErrClosed
	}
	if m.token.BootID != "" {
		return ownership.Token{}, State{}, &ownership.OwnedError{BootID: m.token.BootID}
	}
	m.generation++
	m.token = ownership.Token{Epoch: m.generation, BootID: "node", ActivationID: strconv.FormatInt(m.generation, 10)}
	return m.token, m.value.clone(), nil
}

func (m *memory) Valid(t ownership.Token) bool {
	m.Lock()
	defer m.Unlock()
	return t.BootID != "" && t == m.token
}

func (m *memory) Save(_ context.Context, t ownership.Token, next State) error {
	m.Lock()
	defer m.Unlock()
	m.writes++
	if m.fail != nil {
		if errors.Is(m.fail, ownership.ErrFenced) {
			m.token = ownership.Token{}
		}
		return m.fail
	}
	if t != m.token || next.Version != m.value.Version || next.ID != m.value.ID || m.value.Closed {
		return ownership.ErrFenced
	}
	next.Version++
	m.value = next.clone()
	return nil
}

func (m *memory) Release(_ context.Context, id int64, t ownership.Token, version int64) error {
	m.Lock()
	defer m.Unlock()
	m.releases++
	if m.releaseError != nil {
		return m.releaseError
	}
	if id != m.value.ID || t != m.token || version != m.value.Version {
		return ownership.ErrFenced
	}
	m.token = ownership.Token{}
	return nil
}

func (*memory) Project(context.Context, ownership.Token, State) {}

func mustBind(t testing.TB, r *Runtime, id int64) *Activation {
	t.Helper()
	a, err := r.Bind(t.Context(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLifecycle(t *testing.T) {
	t.Parallel()
	m := new(memory)
	r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
	if _, err := r.Bind(t.Context(), 42, false); !errors.Is(err, ownership.ErrMissing) {
		t.Fatal(err)
	}
	a := mustBind(t, r, 42)
	apply := func(op Action, actor, target int64, want error) {
		t.Helper()
		prior := m.value.Version
		_, err := r.Execute(t.Context(), a, Command{ID: 42, Actor: actor, Target: target, Action: op, Kind: 1}, 100)
		if err == nil {
			err = r.host.Do(t.Context(), 42, func() error {
				if a.slot.State.pending != nil {
					return r.commit(t.Context(), a, a.slot.State.state)
				}
				return nil
			})
		}
		if !errors.Is(err, want) {
			t.Fatalf("%v: got %v want %v", op, err, want)
		}
		if err != nil && m.value.Version != prior {
			t.Fatal("rejected write")
		}
	}
	apply(Request, 2, 0, ErrMissing)
	apply(Create, 1, 0, nil)
	apply(Create, 1, 0, nil)
	if m.value.Version != 1 {
		t.Fatal("duplicate create")
	}
	apply(Create, 2, 0, ErrExists)
	apply(Request, 2, 0, nil)
	apply(Approve, 3, 2, ErrForbidden)
	apply(Approve, 1, 3, ErrNoRequest)
	m.fail = ownership.ErrFenced
	apply(Approve, 1, 2, m.fail)
	if len(m.value.Members) != 1 || !slices.Equal(m.value.Requests, []int64{2}) {
		t.Fatal("failed write leaked")
	}
	m.fail = nil
	a = mustBind(t, r, 42)
	apply(Approve, 1, 2, nil)
	apply(Leave, 1, 0, ErrOwner)
	apply(Leave, 2, 0, nil)
	apply(Accept, 3, 0, ErrNoInvite)
	apply(Invite, 1, 3, nil)
	apply(Accept, 3, 0, nil)
	apply(Kick, 1, 3, nil)
	apply(Close, 1, 0, nil)
	apply(Create, 1, 0, ErrClosed)
	apply(Request, 2, 0, ErrClosed)
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentRequests(t *testing.T) {
	t.Parallel()
	m := new(memory)
	r := NewRuntime(m, func(_ int64, err error) { t.Error(err) })
	call := func(action Action, uid int64) {
		a, err := r.Bind(t.Context(), 1, action == Create)
		if err != nil {
			t.Error(err)
			return
		}
		defer r.Unbind(a)
		_, err = r.Execute(t.Context(), a, Command{ID: 1, Actor: uid, Action: action, Kind: 1}, 10)
		if err != nil {
			t.Error(err)
		}
	}
	call(Create, 1)
	var wg sync.WaitGroup
	for i := int64(2); i <= 8; i++ {
		wg.Go(func() { call(Request, i) })
	}
	wg.Wait()
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(m.value.Requests)
	if !slices.Equal(m.value.Requests, []int64{2, 3, 4, 5, 6, 7, 8}) || m.value.Version != int64(m.writes) || m.generation != 1 || m.releases != 1 {
		t.Fatal(m.value, m.generation, m.releases)
	}
}
