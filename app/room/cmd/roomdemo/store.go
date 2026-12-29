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

// memoryDirectory replaces external storage and leases for one in-process demo room.
// State is cleared when the process exits.
type memoryDirectory struct {
	roomID int64
	node   ownership.Node

	mu     sync.Mutex
	exists bool
	held   bool
	listed bool
	epoch  int64
	token  ownership.Token
	state  space.State
}

func newMemoryDirectory(roomID int64, node ownership.Node) *memoryDirectory {
	return &memoryDirectory{roomID: roomID, node: node}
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
	return nil
}

func (d *memoryDirectory) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 || version < 0 {
		return space.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.validLocked(t) || id != d.roomID || d.state.Version != version {
		return ownership.ErrFenced
	}
	d.held = false
	d.token = ownership.Token{Epoch: t.Epoch}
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
