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

func TestMemoryDirectoryFailedReleaseDoesNotAdvance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-fail-rel")
	dir := newMemoryDirectory(901, node)

	tok1, _, err := dir.Acquire(ctx, 901, true)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	if err := dir.Save(ctx, tok1, space.State{
		ID: 901, Kind: 4, Owner: 17, CreatedAt: 1700000000, Version: 0,
		Members: []space.Member{{UID: 17, JoinedAt: 1700000000}},
	}); err != nil {
		t.Fatalf("save create: %v", err)
	}

	if err := dir.Release(ctx, 902, tok1, 1); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release wrong room = %v, want ErrFenced", err)
	}
	select {
	case err := <-dir.ReleaseErr():
		if !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("release err channel = %v, want ErrFenced", err)
		}
	default:
		t.Fatal("expected release error notification")
	}

	if err := dir.Release(ctx, 901, tok1, 0); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release stale version = %v, want ErrFenced", err)
	}
	select {
	case err := <-dir.ReleaseErr():
		if !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("stale version release err = %v, want ErrFenced", err)
		}
	default:
		t.Fatal("expected stale version release error notification")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := dir.Release(canceled, 901, tok1, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled release = %v, want context.Canceled", err)
	}
	select {
	case ev := <-dir.FirstRelease():
		t.Fatalf("unexpected first release after failed release: %+v", ev)
	default:
	}
	if !dir.Held() || len(dir.Audit().Releases) != 0 {
		t.Fatalf("failed release mutated directory state: held=%t audit=%+v", dir.Held(), dir.Audit())
	}
}

func TestMemoryDirectoryIdleAuditAndReleaseEvents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-idle")
	dir := newMemoryDirectory(901, node)

	tok1, _, err := dir.Acquire(ctx, 901, true)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	if err := dir.Save(ctx, tok1, space.State{
		ID: 901, Kind: 4, Owner: 17, CreatedAt: 1700000000, Version: 0,
		Members: []space.Member{{UID: 17, JoinedAt: 1700000000}},
	}); err != nil {
		t.Fatalf("save create: %v", err)
	}
	if err := dir.Save(ctx, tok1, space.State{
		ID: 901, Kind: 4, Owner: 17, CreatedAt: 1700000000, Version: 1,
		Members: []space.Member{
			{UID: 17, JoinedAt: 1700000000},
			{UID: 82, JoinedAt: 1700000005},
		},
	}); err != nil {
		t.Fatalf("save approve: %v", err)
	}

	if err := dir.Release(ctx, 901, tok1, 2); err != nil {
		t.Fatalf("release 1: %v", err)
	}
	var firstIdle releaseEvent
	select {
	case firstIdle = <-dir.FirstRelease():
	default:
		t.Fatal("expected FirstRelease event after first successful release")
	}
	if err := verifyIdleRelease(901, "boot-idle", firstIdle); err != nil {
		t.Fatalf("verifyIdleRelease: %v", err)
	}

	// Mutating returned event slices must not affect stored state.
	savedSnap := cloneState(firstIdle.State)
	firstIdle.State.Members[0].UID = 999
	firstIdle.State = savedSnap

	// Second generation: non-create acquire, zero saves, second release.
	tok2, reloaded, err := dir.Acquire(ctx, 901, false)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if tok2.Epoch != 2 || tok2.ActivationID == tok1.ActivationID || reloaded.Members[0].UID != 17 {
		t.Fatalf("unexpected second acquire: tok=%+v state=%+v", tok2, reloaded)
	}
	if err := dir.Release(ctx, 901, tok2, 2); err != nil {
		t.Fatalf("release 2: %v", err)
	}
	select {
	case extra := <-dir.FirstRelease():
		t.Fatalf("unexpected second event on FirstRelease: %+v", extra)
	default:
	}

	loaded, err := dir.Load(901)
	if err != nil {
		t.Fatalf("load final: %v", err)
	}
	if err := verifyIdleLifecycle(901, "boot-idle", firstIdle, true, dir.Audit(), loaded); err != nil {
		t.Fatalf("verifyIdleLifecycle failed: %v", err)
	}
}

func TestVerifyIdleReleaseNegativeCases(t *testing.T) {
	t.Parallel()
	good := releaseEvent{
		Seq:          4,
		ID:           901,
		Epoch:        1,
		BootID:       "boot-1",
		ActivationID: "act-1",
		Version:      2,
		State: space.State{
			ID: 901, Kind: 4, Owner: 17, CreatedAt: 1700000000, Version: 2,
			Members: []space.Member{
				{UID: 17, JoinedAt: 1700000000},
				{UID: 82, JoinedAt: 1700000005},
			},
		},
	}
	if err := verifyIdleRelease(901, "boot-1", good); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}

	cases := []struct {
		name   string
		roomID int64
		bootID string
		alter  func(*releaseEvent)
	}{
		{name: "empty_boot", roomID: 901, bootID: ""},
		{name: "wrong_boot", roomID: 901, bootID: "boot-other"},
		{name: "wrong_id", roomID: 902, bootID: "boot-1"},
		{name: "epoch_zero", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.Epoch = 0 }},
		{name: "epoch_two", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.Epoch = 2 }},
		{name: "empty_activation", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.ActivationID = "" }},
		{name: "version_mismatch", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.Version = 3 }},
		{name: "one_member", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.State.Members = e.State.Members[:1] }},
		{name: "pending_request", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.State.Requests = []int64{82} }},
		{name: "closed_room", roomID: 901, bootID: "boot-1", alter: func(e *releaseEvent) { e.State.Closed = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ev := good
			ev.State = cloneState(good.State)
			if tc.alter != nil {
				tc.alter(&ev)
			}
			if err := verifyIdleRelease(tc.roomID, tc.bootID, ev); err == nil {
				t.Fatalf("case %s unexpectedly passed", tc.name)
			}
		})
	}
}

func makeValidIdleFixture() (releaseEvent, directoryAudit, space.State) {
	snap := space.State{
		ID: 901, Kind: 4, Owner: 17, CreatedAt: 1700000000, Version: 2,
		Members: []space.Member{
			{UID: 17, JoinedAt: 1700000000},
			{UID: 82, JoinedAt: 1700000005},
		},
	}
	rel1 := releaseEvent{
		Seq: 4, ID: 901, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 2,
		State: cloneState(snap),
	}
	rel2 := releaseEvent{
		Seq: 6, ID: 901, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Version: 2,
		State: cloneState(snap),
	}
	audit := directoryAudit{
		Acquires: []acquireRecord{
			{Seq: 1, ID: 901, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Create: true, Version: 0},
			{Seq: 5, ID: 901, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Create: false, Version: 2},
		},
		Saves: []saveRecord{
			{Seq: 2, ID: 901, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 1},
			{Seq: 3, ID: 901, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 2},
		},
		Releases: []releaseEvent{rel1, rel2},
		Held:     false,
	}
	return rel1, audit, cloneState(snap)
}

func TestVerifyIdleLifecycleNegativeCases(t *testing.T) {
	t.Parallel()
	rel1, audit, finalState := makeValidIdleFixture()
	if err := verifyIdleLifecycle(901, "boot-1", rel1, true, audit, finalState); err != nil {
		t.Fatalf("valid idle lifecycle rejected: %v", err)
	}

	cases := []struct {
		name        string
		roomID      int64
		bootID      string
		idleEmitted bool
		alter       func(*releaseEvent, *directoryAudit, *space.State)
	}{
		{name: "idle_not_emitted", roomID: 901, bootID: "boot-1", idleEmitted: false},
		{
			name: "r2_only_no_reactivation", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Acquires = a.Acquires[:1]
				a.Releases = a.Releases[:1]
			},
		},
		{
			name: "second_release_missing", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Releases = a.Releases[:1]
			},
		},
		{
			name: "three_generations", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, s *space.State) {
				a.Acquires = append(a.Acquires, acquireRecord{Seq: 7, ID: 901, Epoch: 3, BootID: "boot-1", ActivationID: "act-3", Version: 2})
				a.Releases = append(a.Releases, releaseEvent{Seq: 8, ID: 901, Epoch: 3, BootID: "boot-1", ActivationID: "act-3", Version: 2, State: cloneState(*s)})
			},
		},
		{
			name: "reused_activation_id", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Acquires[1].ActivationID = "act-1"
				a.Releases[1].ActivationID = "act-1"
			},
		},
		{
			name: "second_acquire_create", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Acquires[1].Create = true
			},
		},
		{
			name: "different_boot_on_recovery", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Acquires[1].BootID = "boot-2"
				a.Releases[1].BootID = "boot-2"
			},
		},
		{name: "different_room_id", roomID: 902, bootID: "boot-1", idleEmitted: true},
		{
			name: "acquire_before_first_release", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(e *releaseEvent, a *directoryAudit, _ *space.State) {
				e.Seq = 5
				a.Releases[0].Seq = 5
				a.Acquires[1].Seq = 4
			},
		},
		{
			name: "save_during_recovery", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Saves = append(a.Saves, saveRecord{Seq: 6, ID: 901, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Version: 3})
				a.Releases[1].Seq = 7
			},
		},
		{
			name: "no_initial_saves", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Saves = nil
			},
		},
		{
			name: "still_held", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Held = true
			},
		},
		{
			name: "snapshot_created_at_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, _ *directoryAudit, s *space.State) {
				s.CreatedAt++
			},
		},
		{
			name: "snapshot_joined_at_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, _ *directoryAudit, s *space.State) {
				s.Members[1].JoinedAt++
			},
		},
		{
			name: "snapshot_kind_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, _ *directoryAudit, s *space.State) {
				s.Kind = 5
			},
		},
		{
			name: "snapshot_version_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, _ *directoryAudit, s *space.State) {
				s.Version = 3
			},
		},
		{
			name: "snapshot_invitees_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, _ *directoryAudit, s *space.State) {
				s.Invitees = []int64{99}
			},
		},
		{
			name: "second_release_snapshot_changed", roomID: 901, bootID: "boot-1", idleEmitted: true,
			alter: func(_ *releaseEvent, a *directoryAudit, _ *space.State) {
				a.Releases[1].State.Members[0].JoinedAt++
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ev, a, st := makeValidIdleFixture()
			if tc.alter != nil {
				tc.alter(&ev, &a, &st)
			}
			if err := verifyIdleLifecycle(tc.roomID, tc.bootID, ev, tc.idleEmitted, a, st); err == nil {
				t.Fatalf("case %s unexpectedly passed", tc.name)
			}
		})
	}
}
