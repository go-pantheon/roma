package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type localNode struct {
	bootID  string
	retired atomic.Bool
}

func newLocalNode(bootID string) *localNode {
	return &localNode{bootID: bootID}
}

func (n *localNode) BootID() string { return n.bootID }
func (n *localNode) Valid() bool    { return !n.retired.Load() }
func (n *localNode) Retire()        { n.retired.Store(true) }

func (n *localNode) Alive(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return n.Valid() && id == n.bootID, nil
}

type repoSnapshot struct {
	acquires     int
	saves        int
	releases     int
	version      int64
	lastToken    ownership.Token
	releaseToken ownership.Token
	held         bool
	exists       bool
}

// memoryUserRepo is an in-process BSON UserRepo for one demo player UID.
type memoryUserRepo struct {
	uid  int64
	node ownership.Node

	firstAcquireEntered chan struct{}
	releaseFirstAcquire chan struct{}
	enterOnce           sync.Once
	releaseOnce         sync.Once

	mu           sync.Mutex
	exists       bool
	held         bool
	epoch        int64
	token        ownership.Token
	lastToken    ownership.Token
	releaseToken ownership.Token
	doc          bson.M
	version      int64
	acquires     int
	saves        int
	releases     int
}

func newMemoryUserRepo(node ownership.Node, blockFirstAcquire bool) *memoryUserRepo {
	return newMemoryUserRepoForUID(demoUID, node, blockFirstAcquire)
}

func newMemoryUserRepoForUID(uid int64, node ownership.Node, blockFirstAcquire bool) *memoryUserRepo {
	r := &memoryUserRepo{
		uid:                 uid,
		node:                node,
		firstAcquireEntered: make(chan struct{}),
		releaseFirstAcquire: make(chan struct{}),
	}
	if !blockFirstAcquire {
		r.ReleaseFirstAcquire()
	}
	return r
}

func (r *memoryUserRepo) FirstAcquireEntered() <-chan struct{} {
	return r.firstAcquireEntered
}

func (r *memoryUserRepo) ReleaseFirstAcquire() {
	r.releaseOnce.Do(func() {
		close(r.releaseFirstAcquire)
	})
}

func (r *memoryUserRepo) blockOnFirstAcquire(ctx context.Context) {
	entered := false
	r.enterOnce.Do(func() {
		entered = true
		close(r.firstAcquireEntered)
	})
	if !entered {
		return
	}
	select {
	case <-r.releaseFirstAcquire:
	case <-ctx.Done():
	}
}

func (r *memoryUserRepo) validLocked(t ownership.Token) bool {
	return r.node.Valid() && r.held && t != (ownership.Token{}) && r.token == t
}

func (r *memoryUserRepo) Valid(t ownership.Token) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.validLocked(t)
}

func (r *memoryUserRepo) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if err := ctx.Err(); err != nil {
		return ownership.Token{}, nil, err
	}
	if id <= 0 || id != r.uid {
		return ownership.Token{}, nil, ownership.ErrMissing
	}
	r.blockOnFirstAcquire(ctx)
	if err := ctx.Err(); err != nil {
		return ownership.Token{}, nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.node.Valid() {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	if r.held {
		return ownership.Token{}, nil, &ownership.OwnedError{BootID: r.token.BootID}
	}
	if r.epoch == math.MaxInt64 {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	if !r.exists {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		copied, err := cloneBSONDoc(create)
		if err != nil {
			return ownership.Token{}, nil, err
		}
		copied["id"] = id
		v, _ := bsonInt64(copied["version"])
		r.doc = copied
		r.version = v
		r.exists = true
	}
	raw, err := bson.Marshal(r.doc)
	if err != nil {
		return ownership.Token{}, nil, err
	}
	r.epoch++
	tok := ownership.Token{
		Epoch:        r.epoch,
		BootID:       r.node.BootID(),
		ActivationID: rand.Text(),
	}
	r.token = tok
	r.lastToken = tok
	r.held = true
	r.acquires++
	return tok, raw, nil
}

func (r *memoryUserRepo) Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 || version < 0 || version == math.MaxInt64 || set == nil {
		return ownership.ErrFenced
	}
	for _, k := range []string{"version", "id", "_id", "ownership"} {
		if _, forbidden := set[k]; forbidden {
			return fmt.Errorf("illegal player update field %q", k)
		}
	}
	// Deep-copy before storing because EncodePlayerSnapshot borrows pooled protos.
	copied, err := cloneBSONDoc(set)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.validLocked(t) || !r.exists || id != r.uid || r.version != version {
		return ownership.ErrFenced
	}
	copied["id"] = id
	copied["version"] = version + 1
	r.doc = copied
	r.version = version + 1
	r.saves++
	return nil
}

func (r *memoryUserRepo) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 || version < 0 {
		return ownership.ErrFenced
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.validLocked(t) || !r.exists || id != r.uid || r.version != version {
		return ownership.ErrFenced
	}
	r.held = false
	r.token = ownership.Token{Epoch: t.Epoch}
	r.releaseToken = t
	r.releases++
	return nil
}

func (r *memoryUserRepo) ReleaseCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.releases
}

func (r *memoryUserRepo) Held() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

func (r *memoryUserRepo) Snapshot() repoSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return repoSnapshot{
		acquires:     r.acquires,
		saves:        r.saves,
		releases:     r.releases,
		version:      r.version,
		lastToken:    r.lastToken,
		releaseToken: r.releaseToken,
		held:         r.held,
		exists:       r.exists,
	}
}

func (r *memoryUserRepo) Doc() (bson.M, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.exists {
		return nil, ownership.ErrMissing
	}
	return cloneBSONDoc(r.doc)
}

func cloneBSONDoc(src bson.M) (bson.M, error) {
	raw, err := bson.Marshal(src)
	if err != nil {
		return nil, err
	}
	var dst bson.M
	dec := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
	dec.DefaultDocumentM()
	if err := dec.Decode(&dst); err != nil {
		return nil, err
	}
	if dst == nil {
		dst = make(bson.M)
	}
	return dst, nil
}

func bsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

type ackRecord struct {
	uid         int64
	envUID      int64
	session     string
	token       ownership.Token
	at          time.Time
	releaseSeen int
	heldAtAck   bool
}

type ackTracker struct {
	mu   sync.Mutex
	acks []ackRecord
}

func (t *ackTracker) record(rec ackRecord) {
	t.mu.Lock()
	t.acks = append(t.acks, rec)
	t.mu.Unlock()
}

func (t *ackTracker) snapshot() []ackRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.acks)
}

func verifyDemoOutcome(
	uid int64,
	wantToken ownership.Token,
	closedAt time.Time,
	window time.Duration,
	nodeValid bool,
	acks []ackRecord,
	snap repoSnapshot,
) error {
	if !nodeValid {
		return errors.New("player node is not valid")
	}
	if wantToken.Epoch != 1 || wantToken.BootID == "" || wantToken.ActivationID == "" {
		return fmt.Errorf("invalid expected token: %+v", wantToken)
	}
	if err := verifyAcks(uid, wantToken, closedAt, window, acks); err != nil {
		return err
	}
	return verifyRepoSnapshot(wantToken, snap)
}

func verifyAcks(uid int64, wantToken ownership.Token, closedAt time.Time, window time.Duration, acks []ackRecord) error {
	if len(acks) != 2 {
		return fmt.Errorf("expected 2 successful bind ACKs, got %d", len(acks))
	}
	if acks[0].session == acks[1].session {
		return fmt.Errorf("expected 2 distinct bind sessions, both used %q", acks[0].session)
	}
	for i, ack := range acks {
		if ack.uid != uid || ack.envUID != uid || ack.session == "" {
			return fmt.Errorf("ack %d invalid identity: obj=%d uid=%d session=%q", i, ack.uid, ack.envUID, ack.session)
		}
		if ack.token != wantToken {
			return fmt.Errorf("ack %d token mismatch: got %+v want %+v", i, ack.token, wantToken)
		}
		elapsed := ack.at.Sub(closedAt)
		if elapsed < 0 || elapsed > window {
			return fmt.Errorf("ack %d outside reconnect window (%s): elapsed=%s", i, window, elapsed)
		}
		if ack.releaseSeen != 0 || !ack.heldAtAck {
			return fmt.Errorf("ack %d observed released player: releases=%d held=%t", i, ack.releaseSeen, ack.heldAtAck)
		}
	}
	return nil
}

func verifyRepoSnapshot(wantToken ownership.Token, snap repoSnapshot) error {
	if !snap.exists || snap.held {
		return fmt.Errorf("unexpected player persistence state: exists=%t held=%t", snap.exists, snap.held)
	}
	if snap.acquires != 1 || snap.saves != 1 || snap.releases != 1 {
		return fmt.Errorf("unexpected repo counts: acquire=%d save=%d release=%d", snap.acquires, snap.saves, snap.releases)
	}
	if snap.version != 1 {
		return fmt.Errorf("unexpected player version: got %d want 1", snap.version)
	}
	if snap.lastToken != wantToken || snap.releaseToken != wantToken {
		return fmt.Errorf("token mismatch on shutdown: last=%+v released=%+v want=%+v", snap.lastToken, snap.releaseToken, wantToken)
	}
	return nil
}
