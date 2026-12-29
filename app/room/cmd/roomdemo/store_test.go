package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"testing"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
)

func TestMain(m *testing.M) {
	initProfile()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

func TestMemoryDirectoryOwnershipAndVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-1")
	dir := newMemoryDirectory(72, node)

	// Missing before create and wrong room ID rejected.
	if _, _, err := dir.Acquire(ctx, 72, false); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire missing = %v, want ErrMissing", err)
	}
	if _, _, err := dir.Acquire(ctx, 73, true); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire wrong room = %v, want ErrMissing", err)
	}
	if _, _, err := dir.Acquire(ctx, 0, true); !errors.Is(err, space.ErrInvalid) {
		t.Fatalf("acquire zero = %v, want ErrInvalid", err)
	}
}

func TestMemoryDirectoryFencing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-1")
	dir := newMemoryDirectory(72, node)
	tok1, st, err := dir.Acquire(ctx, 72, true)
	if err != nil {
		t.Fatalf("acquire create: %v", err)
	}
	if tok1.Epoch != 1 || tok1.BootID != "boot-1" || tok1.ActivationID == "" || st.ID != 72 || st.Version != 0 {
		t.Fatalf("unexpected token=%+v state=%+v", tok1, st)
	}
	if !dir.Valid(tok1) || !dir.Held() {
		t.Fatal("expected valid held token")
	}

	// Same key cannot be double-acquired while held.
	var owned *ownership.OwnedError
	if _, _, err := dir.Acquire(ctx, 72, true); !errors.As(err, &owned) || owned.BootID != "boot-1" {
		t.Fatalf("double acquire = %v, want OwnedError(boot-1)", err)
	}

	// Cross-key, bad token, bad version, and invalid payload must be rejected.
	validCreate := space.State{
		ID: 72, Kind: 4, Owner: 17, CreatedAt: 100, Version: 0,
		Members: []space.Member{{UID: 17, JoinedAt: 100}},
	}
	badKey := validCreate
	badKey.ID = 73
	if err := dir.Save(ctx, tok1, badKey); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong key = %v, want ErrFenced", err)
	}
	badTok := tok1
	badTok.ActivationID = "other"
	if err := dir.Save(ctx, badTok, validCreate); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong activation = %v, want ErrFenced", err)
	}
	if err := dir.Save(ctx, ownership.Token{}, validCreate); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save zero token = %v, want ErrFenced", err)
	}
	badVer := validCreate
	badVer.Version = 1
	if err := dir.Save(ctx, tok1, badVer); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong version = %v, want ErrFenced", err)
	}
	badInvalid := validCreate
	badInvalid.Kind = 0
	if err := dir.Save(ctx, tok1, badInvalid); !errors.Is(err, space.ErrInvalid) {
		t.Fatalf("save invalid kind = %v, want ErrInvalid", err)
	}

	// Valid create save advances version from 0 -> 1.
	if err := dir.Save(ctx, tok1, validCreate); err != nil {
		t.Fatalf("save create: %v", err)
	}
	// Stale version 0 must now be fenced.
	if err := dir.Save(ctx, tok1, validCreate); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save stale version = %v, want ErrFenced", err)
	}
	// Release with wrong version, wrong key, or wrong token must be fenced.
	if err := dir.Release(ctx, 72, tok1, 0); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release stale version = %v, want ErrFenced", err)
	}
	if err := dir.Release(ctx, 73, tok1, 1); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release wrong key = %v, want ErrFenced", err)
	}
	if err := dir.Release(ctx, 72, badTok, 1); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release wrong token = %v, want ErrFenced", err)
	}
	if err := dir.Release(ctx, 72, tok1, 1); err != nil {
		t.Fatalf("release: %v", err)
	}
	if dir.Valid(tok1) || dir.Held() {
		t.Fatal("token must be invalid after release")
	}

	checkReactivation(t, dir, node, tok1)
}

func checkReactivation(t *testing.T, dir *memoryDirectory, node *localNode, tok1 ownership.Token) {
	t.Helper()
	ctx := t.Context()
	tok2, reloaded, err := dir.Acquire(ctx, 72, false)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if tok2.Epoch != 2 || tok2.ActivationID == tok1.ActivationID || reloaded.Version != 1 {
		t.Fatalf("unexpected re-acquire token=%+v state=%+v", tok2, reloaded)
	}
	next := reloaded
	next.Members = append(next.Members, space.Member{UID: 82, JoinedAt: 101})
	if err := dir.Save(ctx, tok1, next); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save with stale epoch token = %v, want ErrFenced", err)
	}
	if err := dir.Save(ctx, tok2, next); err != nil {
		t.Fatalf("save with epoch 2 token: %v", err)
	}

	// Retired node fences all operations.
	node.Retire()
	if dir.Valid(tok2) {
		t.Fatal("retired node must invalidate token")
	}
	if err := dir.Save(ctx, tok2, space.State{ID: 72, Kind: 4, Owner: 17, Version: 2}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save after retire = %v, want ErrFenced", err)
	}
	if err := dir.Release(ctx, 72, tok2, 2); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release after retire = %v, want ErrFenced", err)
	}
	if _, err := dir.List(ctx, 0, 20); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("list after retire = %v, want ErrFenced", err)
	}
}

func TestMemoryDirectorySnapshotIsolationAndTombstone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-iso")
	dir := newMemoryDirectory(math.MaxInt64, node)

	tok, _, err := dir.Acquire(ctx, math.MaxInt64, true)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	in := space.State{
		ID: math.MaxInt64, Kind: 4, Owner: 17, CreatedAt: 100, Version: 0,
		Members:  []space.Member{{UID: 17, JoinedAt: 100}},
		Requests: []int64{82},
		Invitees: []int64{99},
	}
	if err := dir.Save(ctx, tok, in); err != nil {
		t.Fatalf("save: %v", err)
	}
	dir.Project(ctx, tok, space.State{ID: math.MaxInt64, Version: 1})

	// Mutate caller slices after Save.
	in.Members[0].UID = 999
	in.Requests[0] = 999
	in.Invitees[0] = 999

	loaded, err := dir.Load(math.MaxInt64)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Members[0].UID != 17 || loaded.Requests[0] != 82 || loaded.Invitees[0] != 99 {
		t.Fatalf("save did not isolate slices: %+v", loaded)
	}

	// Mutate slices returned by Load and List.
	loaded.Members[0].UID = 555
	loaded.Requests[0] = 555
	listed, err := dir.List(ctx, 0, 20)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list = %+v, err=%v", listed, err)
	}
	listed[0].Members[0].UID = 666

	// Release, re-acquire, and mutate returned state.
	if err := dir.Release(ctx, math.MaxInt64, tok, 1); err != nil {
		t.Fatalf("release: %v", err)
	}
	tok2, acq, err := dir.Acquire(ctx, math.MaxInt64, false)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if acq.Members[0].UID != 17 || acq.Requests[0] != 82 || acq.Invitees[0] != 99 {
		t.Fatalf("load/list mutated stored state: %+v", acq)
	}
	acq.Members[0].UID = 777

	check, err := dir.Load(math.MaxInt64)
	if err != nil {
		t.Fatalf("load check: %v", err)
	}
	if check.Members[0].UID != 17 {
		t.Fatalf("acquire did not isolate slices: %+v", check)
	}

	// Closing creates permanent tombstone that blocks further save and acquire.
	closed := check
	closed.Closed = true
	closed.Members, closed.Requests, closed.Invitees = nil, nil, nil
	if err := dir.Save(ctx, tok2, closed); err != nil {
		t.Fatalf("save close: %v", err)
	}
	if err := dir.Save(ctx, tok2, space.State{ID: math.MaxInt64, Kind: 4, Owner: 17, Version: 2}); !errors.Is(err, ownership.ErrClosed) {
		t.Fatalf("save on closed = %v, want ErrClosed", err)
	}
	if err := dir.Release(ctx, math.MaxInt64, tok2, 2); err != nil {
		t.Fatalf("release closed: %v", err)
	}
	if _, _, err := dir.Acquire(ctx, math.MaxInt64, true); !errors.Is(err, ownership.ErrClosed) {
		t.Fatalf("acquire closed tombstone = %v, want ErrClosed", err)
	}
}

func TestMemoryDirectoryCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	node := newLocalNode("boot-cancel")
	dir := newMemoryDirectory(1, node)
	if _, _, err := dir.Acquire(ctx, 1, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire canceled = %v, want context.Canceled", err)
	}
	if alive, err := node.Alive(ctx, "boot-cancel"); alive || !errors.Is(err, context.Canceled) {
		t.Fatalf("alive canceled = (%t, %v), want (false, context.Canceled)", alive, err)
	}
}

func TestVerifySavedNegativeCases(t *testing.T) {
	t.Parallel()
	good := space.State{
		ID: 72, Kind: 4, Owner: 17, Version: 2,
		Members: []space.Member{{UID: 17}, {UID: 82}},
	}
	if err := verifySaved(72, good, false); err != nil {
		t.Fatalf("valid state rejected: %v", err)
	}
	cases := []struct {
		name  string
		held  bool
		alter func(*space.State)
	}{
		{name: "still_held", held: true},
		{name: "wrong_id", alter: func(s *space.State) { s.ID = 73 }},
		{name: "closed", alter: func(s *space.State) { s.Closed = true }},
		{name: "version_zero", alter: func(s *space.State) { s.Version = 0 }},
		{name: "wrong_owner", alter: func(s *space.State) { s.Owner = 82 }},
		{name: "one_member", alter: func(s *space.State) { s.Members = []space.Member{{UID: 17}} }},
		{name: "extra_member", alter: func(s *space.State) { s.Members = append(s.Members, space.Member{UID: 99}) }},
		{name: "pending_request", alter: func(s *space.State) { s.Requests = []int64{82} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := cloneState(good)
			if tc.alter != nil {
				tc.alter(&s)
			}
			if err := verifySaved(72, s, tc.held); err == nil {
				t.Fatalf("case %s unexpectedly passed", tc.name)
			}
		})
	}
}
