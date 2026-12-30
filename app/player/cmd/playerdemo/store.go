package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	profileReads int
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

	mu            sync.Mutex
	exists        bool
	held          bool
	epoch         int64
	token         ownership.Token
	lastToken     ownership.Token
	releaseToken  ownership.Token
	changeReceipt string
	commitReceipt string
	commitDigest  string
	doc           bson.M
	version       int64
	acquires      int
	saves         int
	releases      int
	profileReads  int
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
		nextEpoch := r.epoch + 1
		tok := ownership.Token{
			Epoch:        nextEpoch,
			BootID:       r.node.BootID(),
			ActivationID: rand.Text(),
		}
		var commitReceipt, commitDigest string
		if v > 0 {
			encoded, encErr := bson.Marshal(copied)
			if encErr != nil {
				return ownership.Token{}, nil, encErr
			}
			sum := sha256.Sum256(encoded)
			commitReceipt = tok.ActivationID
			commitDigest = hex.EncodeToString(sum[:])
		}
		copied["ownership"] = buildOwnershipMeta(nextEpoch, tok.BootID, tok.ActivationID, tok.ActivationID, v, commitReceipt, commitDigest)
		raw, err := bson.Marshal(copied)
		if err != nil {
			return ownership.Token{}, nil, err
		}
		r.doc = copied
		r.version = v
		r.exists = true
		r.epoch = nextEpoch
		r.token = tok
		r.lastToken = tok
		r.held = true
		r.changeReceipt = tok.ActivationID
		r.commitReceipt = commitReceipt
		r.commitDigest = commitDigest
		r.acquires++
		return tok, raw, nil
	}
	nextEpoch := r.epoch + 1
	tok := ownership.Token{
		Epoch:        nextEpoch,
		BootID:       r.node.BootID(),
		ActivationID: rand.Text(),
	}
	prevMeta := r.doc["ownership"]
	r.doc["ownership"] = buildOwnershipMeta(nextEpoch, tok.BootID, tok.ActivationID, tok.ActivationID, r.version, r.commitReceipt, r.commitDigest)
	raw, err := bson.Marshal(r.doc)
	if err != nil {
		r.doc["ownership"] = prevMeta
		return ownership.Token{}, nil, err
	}
	r.epoch = nextEpoch
	r.token = tok
	r.lastToken = tok
	r.held = true
	r.changeReceipt = tok.ActivationID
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
	encodedSet, err := bson.Marshal(set)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(encodedSet)
	digest := hex.EncodeToString(sum[:])
	receipt := rand.Text()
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
	nextVersion := version + 1
	copied["id"] = id
	copied["version"] = nextVersion
	copied["ownership"] = buildOwnershipMeta(r.epoch, r.token.BootID, r.token.ActivationID, r.changeReceipt, nextVersion, receipt, digest)
	r.doc = copied
	r.version = nextVersion
	r.commitReceipt = receipt
	r.commitDigest = digest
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
	receipt := rand.Text()
	r.held = false
	r.token = ownership.Token{Epoch: t.Epoch}
	r.releaseToken = t
	r.changeReceipt = receipt
	r.doc["ownership"] = buildOwnershipMeta(r.epoch, "", "", receipt, r.version, r.commitReceipt, r.commitDigest)
	r.releases++
	return nil
}

func buildOwnershipMeta(
	epoch int64,
	bootID, activationID, changeReceipt string,
	version int64,
	commitReceipt, commitDigest string,
) bson.M {
	meta := bson.M{
		"epoch":      epoch,
		"boot":       bootID,
		"activation": activationID,
		"change":     changeReceipt,
	}
	if version > 0 {
		meta["commit"] = commitReceipt
		meta["digest"] = commitDigest
	}
	return meta
}

func (r *memoryUserRepo) ReleaseCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.releases
}

func (r *memoryUserRepo) ProfileReads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profileReads
}

// ReadRaw serves a pure read-only BSON lookup for the cross-server self-profile
// storage boundary without acquiring ownership or mutating version/saves/releases.
func (r *memoryUserRepo) ReadRaw(ctx context.Context, id int64) (bson.Raw, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id <= 0 || id != r.uid {
		return nil, ownership.ErrMissing
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profileReads++
	if !r.exists {
		return nil, ownership.ErrMissing
	}
	raw, err := bson.Marshal(r.doc)
	if err != nil {
		return nil, err
	}
	return bson.Raw(bytes.Clone(raw)), nil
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
		profileReads: r.profileReads,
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
