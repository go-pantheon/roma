package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
)

type localNode struct {
	bootID  string
	retired atomic.Bool
}

func newLocalNode(bootID string) *localNode {
	return &localNode{bootID: bootID}
}

func (n *localNode) BootID() string { return n.bootID }

func (n *localNode) Valid() bool { return !n.retired.Load() }

func (n *localNode) Retire() { n.retired.Store(true) }

func (n *localNode) Alive(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return n.Valid() && id == n.bootID, nil
}

type acquireRecord struct {
	Seq          uint64
	ID           int64
	Epoch        int64
	BootID       string
	ActivationID string
	Create       bool
	Version      int64
}

type saveRecord struct {
	Seq          uint64
	ID           int64
	Epoch        int64
	BootID       string
	ActivationID string
	Version      int64
}

type releaseEvent struct {
	Seq          uint64
	ID           int64
	Epoch        int64
	BootID       string
	ActivationID string
	Version      int64
	State        space.State
}

type directoryAudit struct {
	Acquires []acquireRecord
	Saves    []saveRecord
	Releases []releaseEvent
	Held     bool
}

// memoryDirectory replaces external storage and leases for one in-process demo room.
// State is cleared when the process exits.
type memoryDirectory struct {
	roomID int64
	node   ownership.Node

	firstRelease chan releaseEvent
	releaseErr   chan error

	mu       sync.Mutex
	exists   bool
	held     bool
	listed   bool
	epoch    int64
	token    ownership.Token
	state    space.State
	seq      uint64
	acquires []acquireRecord
	saves    []saveRecord
	releases []releaseEvent
}

func newMemoryDirectory(roomID int64, node ownership.Node) *memoryDirectory {
	return &memoryDirectory{
		roomID:       roomID,
		node:         node,
		firstRelease: make(chan releaseEvent, 1),
		releaseErr:   make(chan error, 1),
	}
}

func (d *memoryDirectory) notifyReleaseErr(err error) {
	select {
	case d.releaseErr <- err:
	default:
	}
}

func (d *memoryDirectory) FirstRelease() <-chan releaseEvent {
	return d.firstRelease
}

func (d *memoryDirectory) ReleaseErr() <-chan error {
	return d.releaseErr
}

func (d *memoryDirectory) Audit() directoryAudit {
	d.mu.Lock()
	defer d.mu.Unlock()
	releases := make([]releaseEvent, len(d.releases))
	for i, r := range d.releases {
		r.State = cloneState(r.State)
		releases[i] = r
	}
	return directoryAudit{
		Acquires: slices.Clone(d.acquires),
		Saves:    slices.Clone(d.saves),
		Releases: releases,
		Held:     d.held,
	}
}

func cloneState(s space.State) space.State {
	s.Members = slices.Clone(s.Members)
	s.Requests = slices.Clone(s.Requests)
	s.Invitees = slices.Clone(s.Invitees)
	return s
}

func (d *memoryDirectory) validLocked(t ownership.Token) bool {
	return d.node.Valid() && d.held && t != (ownership.Token{}) && d.token == t
}

func (d *memoryDirectory) Acquire(ctx context.Context, id int64, create bool) (ownership.Token, space.State, error) {
	if err := ctx.Err(); err != nil {
		return ownership.Token{}, space.State{}, err
	}
	if id <= 0 {
		return ownership.Token{}, space.State{}, space.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.node.Valid() {
		return ownership.Token{}, space.State{}, ownership.ErrFenced
	}
	if id != d.roomID || (!d.exists && !create) {
		return ownership.Token{}, space.State{}, ownership.ErrMissing
	}
	if d.exists && d.state.Closed {
		return ownership.Token{}, cloneState(d.state), ownership.ErrClosed
	}
	if d.held {
		return ownership.Token{}, space.State{}, &ownership.OwnedError{BootID: d.token.BootID}
	}
	if d.epoch == math.MaxInt64 {
		return ownership.Token{}, space.State{}, space.ErrInvalid
	}
	if !d.exists {
		d.exists = true
		d.state = space.State{ID: id}
	}
	d.epoch++
	d.token = ownership.Token{
		Epoch:        d.epoch,
		BootID:       d.node.BootID(),
		ActivationID: rand.Text(),
	}
	d.held = true
	d.seq++
	d.acquires = append(d.acquires, acquireRecord{
		Seq:          d.seq,
		ID:           id,
		Epoch:        d.epoch,
		BootID:       d.token.BootID,
		ActivationID: d.token.ActivationID,
		Create:       create,
		Version:      d.state.Version,
	})
	return d.token, cloneState(d.state), nil
}

func (d *memoryDirectory) Valid(t ownership.Token) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.validLocked(t)
}

func (d *memoryDirectory) Save(ctx context.Context, t ownership.Token, s space.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.ID <= 0 || s.Kind <= 0 || s.Owner <= 0 || s.Version < 0 || s.Version == math.MaxInt64 || (s.Version == 0 && s.Closed) {
		return space.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.validLocked(t) || s.ID != d.roomID {
		return ownership.ErrFenced
	}
	if d.state.Closed {
		return ownership.ErrClosed
	}
	if d.state.Version != s.Version {
		return ownership.ErrFenced
	}
	next := cloneState(s)
	next.Version++
	d.state = next
	d.seq++
	d.saves = append(d.saves, saveRecord{
		Seq:          d.seq,
		ID:           s.ID,
		Epoch:        t.Epoch,
		BootID:       t.BootID,
		ActivationID: t.ActivationID,
		Version:      next.Version,
	})
	return nil
}

func (d *memoryDirectory) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if err := ctx.Err(); err != nil {
		d.notifyReleaseErr(err)
		return err
	}
	if id <= 0 || version < 0 {
		d.notifyReleaseErr(space.ErrInvalid)
		return space.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.validLocked(t) || id != d.roomID || d.state.Version != version {
		d.notifyReleaseErr(ownership.ErrFenced)
		return ownership.ErrFenced
	}
	d.held = false
	d.token = ownership.Token{Epoch: t.Epoch}
	d.seq++
	ev := releaseEvent{
		Seq:          d.seq,
		ID:           id,
		Epoch:        t.Epoch,
		BootID:       t.BootID,
		ActivationID: t.ActivationID,
		Version:      version,
		State:        cloneState(d.state),
	}
	d.releases = append(d.releases, ev)
	if len(d.releases) == 1 {
		ev.State = cloneState(ev.State)
		d.firstRelease <- ev
	}
	return nil
}

func (d *memoryDirectory) Project(ctx context.Context, t ownership.Token, s space.State) {
	if ctx.Err() != nil || s.Version <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.validLocked(t) || s.ID != d.roomID {
		return
	}
	d.listed = !s.Closed
}

func (d *memoryDirectory) List(ctx context.Context, offset, limit int64) ([]space.State, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || limit <= 0 || limit > 100 || offset > 1000000 {
		return nil, space.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.node.Valid() {
		return nil, ownership.ErrFenced
	}
	if !d.exists || d.state.Version <= 0 || d.state.Closed || !d.listed || offset > 0 {
		return nil, nil
	}
	return []space.State{cloneState(d.state)}, nil
}

func (d *memoryDirectory) Load(id int64) (space.State, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.exists || d.state.ID != id || d.state.Version <= 0 {
		return space.State{}, space.ErrMissing
	}
	return cloneState(d.state), nil
}

func (d *memoryDirectory) Held() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held
}

func verifySaved(roomID int64, s space.State, held bool) error {
	if held {
		return errors.New("room ownership still held after drain")
	}
	if s.ID != roomID || s.Closed || s.Version <= 0 {
		return fmt.Errorf("unexpected saved room header: id=%d closed=%t version=%d", s.ID, s.Closed, s.Version)
	}
	if s.Owner != 17 || len(s.Members) != 2 || !s.Has(17) || !s.Has(82) || len(s.Requests) != 0 {
		return fmt.Errorf("unexpected saved room state: owner=%d members=%d requests=%d", s.Owner, len(s.Members), len(s.Requests))
	}
	return nil
}

func statesEqual(a, b space.State) bool {
	return a.ID == b.ID &&
		a.Kind == b.Kind &&
		a.Owner == b.Owner &&
		a.CreatedAt == b.CreatedAt &&
		a.Version == b.Version &&
		a.Closed == b.Closed &&
		slices.Equal(a.Members, b.Members) &&
		slices.Equal(a.Requests, b.Requests) &&
		slices.Equal(a.Invitees, b.Invitees)
}

func verifyIdleRelease(roomID int64, bootID string, ev releaseEvent) error {
	if bootID == "" || ev.BootID != bootID {
		return fmt.Errorf("unexpected idle release boot: got %q want %q", ev.BootID, bootID)
	}
	if ev.ID != roomID || ev.Epoch != 1 || ev.ActivationID == "" {
		return fmt.Errorf("unexpected idle release header: id=%d epoch=%d activation=%q", ev.ID, ev.Epoch, ev.ActivationID)
	}
	if ev.Version <= 0 || ev.Version != ev.State.Version {
		return fmt.Errorf("idle release version mismatch: event=%d state=%d", ev.Version, ev.State.Version)
	}
	return verifySaved(roomID, ev.State, false)
}

func verifyIdleLifecycle(roomID int64, bootID string, firstIdle releaseEvent, idleEmitted bool, audit directoryAudit, finalState space.State) error {
	if !idleEmitted {
		return errors.New("idle release did not occur before shutdown")
	}
	if err := verifyIdleRelease(roomID, bootID, firstIdle); err != nil {
		return err
	}
	if err := verifySaved(roomID, finalState, audit.Held); err != nil {
		return err
	}
	if err := verifyIdleAcquires(roomID, bootID, firstIdle, audit.Acquires); err != nil {
		return err
	}
	if err := verifyIdleReleases(roomID, bootID, firstIdle, audit.Acquires, audit.Releases); err != nil {
		return err
	}
	if err := verifyIdleSaves(roomID, bootID, audit.Acquires[0], audit.Releases[0], audit.Saves); err != nil {
		return err
	}
	if !statesEqual(firstIdle.State, audit.Releases[0].State) ||
		!statesEqual(firstIdle.State, audit.Releases[1].State) ||
		!statesEqual(firstIdle.State, finalState) {
		return errors.New("room snapshot changed across idle release and reactivation")
	}
	return nil
}

func verifyIdleAcquires(roomID int64, bootID string, firstIdle releaseEvent, acquires []acquireRecord) error {
	if len(acquires) != 2 {
		return fmt.Errorf("expected 2 acquisitions across idle reactivation, got %d", len(acquires))
	}
	first, second := acquires[0], acquires[1]
	if first.ID != roomID || first.BootID != bootID || first.Epoch != 1 || first.ActivationID == "" || !first.Create || first.Version != 0 {
		return fmt.Errorf("unexpected first acquisition: %+v", first)
	}
	if second.ID != roomID || second.BootID != bootID || second.Epoch != 2 || second.ActivationID == "" || second.Create || second.Version != firstIdle.Version {
		return fmt.Errorf("unexpected second acquisition: %+v", second)
	}
	if first.ActivationID == second.ActivationID {
		return errors.New("reactivation reused first activation ID")
	}
	return nil
}

func verifyIdleReleases(roomID int64, bootID string, firstIdle releaseEvent, acquires []acquireRecord, releases []releaseEvent) error {
	if len(releases) != 2 {
		return fmt.Errorf("expected 2 successful releases across idle reactivation, got %d", len(releases))
	}
	r1, r2 := releases[0], releases[1]
	if r1.Seq != firstIdle.Seq || r1.ID != roomID || r1.BootID != bootID || r1.Epoch != 1 ||
		r1.ActivationID != acquires[0].ActivationID || r1.Version != firstIdle.Version {
		return fmt.Errorf("unexpected first release: %+v", r1)
	}
	if r2.ID != roomID || r2.BootID != bootID || r2.Epoch != 2 ||
		r2.ActivationID != acquires[1].ActivationID || r2.Version != firstIdle.Version {
		return fmt.Errorf("unexpected second release: %+v", r2)
	}
	if acquires[0].Seq >= r1.Seq || r1.Seq >= acquires[1].Seq || acquires[1].Seq >= r2.Seq {
		return fmt.Errorf("unexpected lifecycle order: acq1=%d rel1=%d acq2=%d rel2=%d",
			acquires[0].Seq, r1.Seq, acquires[1].Seq, r2.Seq)
	}
	return nil
}

func verifyIdleSaves(roomID int64, bootID string, firstAcq acquireRecord, firstRel releaseEvent, saves []saveRecord) error {
	if len(saves) == 0 {
		return errors.New("expected initial room saves before idle release")
	}
	for _, sv := range saves {
		if sv.ID != roomID || sv.BootID != bootID || sv.Epoch != 1 || sv.ActivationID != firstAcq.ActivationID {
			return fmt.Errorf("unexpected save outside first activation: %+v", sv)
		}
		if sv.Seq <= firstAcq.Seq || sv.Seq >= firstRel.Seq {
			return fmt.Errorf("unexpected save during or after idle release: %+v", sv)
		}
	}
	if saves[len(saves)-1].Version != firstRel.Version {
		return fmt.Errorf("last save version %d does not match released version %d", saves[len(saves)-1].Version, firstRel.Version)
	}
	return nil
}
