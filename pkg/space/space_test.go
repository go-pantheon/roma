package space

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

type memory struct {
	sync.Mutex
	value State
	fail  error
}

func (m *memory) Load(_ context.Context, id int64) (State, error) {
	m.Lock()
	defer m.Unlock()
	if m.value.ID != id {
		return State{}, ErrMissing
	}
	return m.value, nil
}
func (m *memory) Commit(_ context.Context, prev int64, next State) error {
	m.Lock()
	defer m.Unlock()
	if m.fail != nil {
		return m.fail
	}
	if prev != m.value.Version {
		return ErrConflict
	}
	m.value = next
	return nil
}

func TestLifecycle(t *testing.T) {
	t.Parallel()
	m := new(memory)
	apply := func(op Action, actor, target int64, want error) {
		t.Helper()
		prior := m.value.Version
		_, err := Execute(t.Context(), m, Command{ID: 42, Actor: actor, Target: target, Action: op, Kind: 1}, 100)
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
	apply(Request, 2, 0, nil)
	apply(Approve, 3, 2, ErrForbidden)
	apply(Approve, 1, 3, ErrNoRequest)
	m.fail = errors.New("storage offline")
	apply(Approve, 1, 2, m.fail)
	if len(m.value.Members) != 1 || !slices.Equal(m.value.Requests, []int64{2}) {
		t.Fatal("failed write leaked")
	}
	m.fail = nil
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
}

func TestConcurrentRequests(t *testing.T) {
	t.Parallel()
	m := new(memory)
	call := func(a Action, uid int64) {
		_, err := Execute(t.Context(), m, Command{ID: 1, Actor: uid, Action: a, Kind: 1}, 10)
		if err != nil {
			t.Error(err)
		}
	}
	call(Create, 1)
	var wg sync.WaitGroup
	for i := int64(2); i <= 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); call(Request, i) }()
	}
	wg.Wait()
	slices.Sort(m.value.Requests)
	if !slices.Equal(m.value.Requests, []int64{2, 3, 4, 5, 6, 7, 8}) || m.value.Version != 8 {
		t.Fatal(m.value)
	}
}
