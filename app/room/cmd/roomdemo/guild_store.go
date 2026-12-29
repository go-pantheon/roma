package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	guildDemoID         int64 = 72
	guildReleaseBufSize int   = 64
)

var errGuildInvalid = errors.New("invalid guild store arguments")

type guildReleaseEvent struct {
	Seq          uint64
	ID           int64
	Epoch        int64
	BootID       string
	ActivationID string
	Version      int64
	Raw          bson.Raw
}

type guildSnapshot struct {
	ID      int64
	Version int64
	Closed  bool
	Raw     bson.Raw
}

type guildStoreAudit struct {
	Acquires []acquireRecord
	Saves    []saveRecord
	Releases []guildReleaseEvent
	Held     bool
}

// memoryGuildStore replaces external MongoDB storage and ownership leases for
// one in-process demo guild, mirroring ownership.Store's BSON _id/version/closed
// and token/version CAS semantics without implementing guild business logic.
type memoryGuildStore struct {
	guildID int64
	node    ownership.Node

	releaseCh  chan guildReleaseEvent
	releaseErr chan error

	mu       sync.Mutex
	exists   bool
	held     bool
	closed   bool
	epoch    int64
	version  int64
	token    ownership.Token
	raw      bson.Raw
	seq      uint64
	acquires []acquireRecord
	saves    []saveRecord
	releases []guildReleaseEvent
}

func newMemoryGuildStore(guildID int64, node ownership.Node) *memoryGuildStore {
	return &memoryGuildStore{
		guildID:    guildID,
		node:       node,
		releaseCh:  make(chan guildReleaseEvent, guildReleaseBufSize),
		releaseErr: make(chan error, 1),
	}
}

func (s *memoryGuildStore) notifyReleaseErr(err error) {
	select {
	case s.releaseErr <- err:
	default:
	}
}

func (s *memoryGuildStore) Releases() <-chan guildReleaseEvent {
	return s.releaseCh
}

func (s *memoryGuildStore) ReleaseErr() <-chan error {
	return s.releaseErr
}

func (s *memoryGuildStore) Held() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

func (s *memoryGuildStore) Load(id int64) (guildSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exists || id != s.guildID || s.version <= 0 {
		return guildSnapshot{}, ownership.ErrMissing
	}
	return guildSnapshot{
		ID:      s.guildID,
		Version: s.version,
		Closed:  s.closed,
		Raw:     bytes.Clone(s.raw),
	}, nil
}

func (s *memoryGuildStore) Audit() guildStoreAudit {
	s.mu.Lock()
	defer s.mu.Unlock()
	releases := make([]guildReleaseEvent, len(s.releases))
	for i, r := range s.releases {
		r.Raw = bytes.Clone(r.Raw)
		releases[i] = r
	}
	return guildStoreAudit{
		Acquires: slices.Clone(s.acquires),
		Saves:    slices.Clone(s.saves),
		Releases: releases,
		Held:     s.held,
	}
}

func (s *memoryGuildStore) validLocked(t ownership.Token) bool {
	return s.node.Valid() && s.held && t != (ownership.Token{}) && s.token == t
}

func (s *memoryGuildStore) Valid(t ownership.Token) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validLocked(t)
}

func (s *memoryGuildStore) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if err := ctx.Err(); err != nil {
		return ownership.Token{}, nil, err
	}
	if id <= 0 {
		return ownership.Token{}, nil, errGuildInvalid
	}
	alive, err := s.node.Alive(ctx, s.node.BootID())
	if err != nil {
		return ownership.Token{}, nil, err
	}
	if !alive {
		return ownership.Token{}, nil, ownership.ErrFenced
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	if id != s.guildID {
		return ownership.Token{}, nil, ownership.ErrMissing
	}
	if !s.exists {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		raw, ver, err := encodeGuildCreate(id, create)
		if err != nil {
			return ownership.Token{}, nil, err
		}
		s.exists = true
		s.raw = raw
		s.version = ver
		s.closed = false
	} else {
		if s.closed {
			return ownership.Token{}, bytes.Clone(s.raw), ownership.ErrClosed
		}
		if s.held {
			return ownership.Token{}, nil, &ownership.OwnedError{BootID: s.token.BootID}
		}
		if s.epoch == math.MaxInt64 {
			return ownership.Token{}, nil, errGuildInvalid
		}
	}

	s.epoch++
	s.token = ownership.Token{
		Epoch:        s.epoch,
		BootID:       s.node.BootID(),
		ActivationID: rand.Text(),
	}
	s.held = true
	s.seq++
	s.acquires = append(s.acquires, acquireRecord{
		Seq:          s.seq,
		ID:           id,
		Epoch:        s.epoch,
		BootID:       s.token.BootID,
		ActivationID: s.token.ActivationID,
		Create:       create != nil,
		Version:      s.version,
	})
	return s.token, bytes.Clone(s.raw), nil
}

func (s *memoryGuildStore) Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 || version < 0 || version == math.MaxInt64 || set == nil {
		return errGuildInvalid
	}
	if !validGuildFields(set, false) {
		return errGuildInvalid
	}
	setRaw, err := bson.Marshal(set)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.validLocked(t) || id != s.guildID {
		return ownership.ErrFenced
	}
	if s.closed {
		return ownership.ErrClosed
	}
	if s.version != version {
		return ownership.ErrFenced
	}

	nextVersion := version + 1
	nextRaw, nextClosed, err := mergeGuildSave(s.raw, id, nextVersion, bson.Raw(setRaw))
	if err != nil {
		return err
	}
	s.raw = nextRaw
	s.version = nextVersion
	s.closed = nextClosed
	s.seq++
	s.saves = append(s.saves, saveRecord{
		Seq:          s.seq,
		ID:           id,
		Epoch:        t.Epoch,
		BootID:       t.BootID,
		ActivationID: t.ActivationID,
		Version:      nextVersion,
	})
	return nil
}

func (s *memoryGuildStore) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if err := ctx.Err(); err != nil {
		s.notifyReleaseErr(err)
		return err
	}
	if id <= 0 || version < 0 {
		s.notifyReleaseErr(errGuildInvalid)
		return errGuildInvalid
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.validLocked(t) || id != s.guildID || s.version != version {
		s.notifyReleaseErr(ownership.ErrFenced)
		return ownership.ErrFenced
	}

	s.held = false
	s.token = ownership.Token{Epoch: t.Epoch}
	s.seq++
	ev := guildReleaseEvent{
		Seq:          s.seq,
		ID:           id,
		Epoch:        t.Epoch,
		BootID:       t.BootID,
		ActivationID: t.ActivationID,
		Version:      version,
		Raw:          bytes.Clone(s.raw),
	}
	s.releases = append(s.releases, ev)
	select {
	case s.releaseCh <- guildReleaseEvent{
		Seq:          ev.Seq,
		ID:           ev.ID,
		Epoch:        ev.Epoch,
		BootID:       ev.BootID,
		ActivationID: ev.ActivationID,
		Version:      ev.Version,
		Raw:          bytes.Clone(ev.Raw),
	}:
	default:
	}
	return nil
}

func validGuildFields(m bson.M, create bool) bool {
	for k := range m {
		if k == "" || strings.HasPrefix(k, "$") || strings.ContainsAny(k, ".\x00") {
			return false
		}
		switch k {
		case "ownership":
			return false
		case "_id", "id", "version":
			if !create {
				return false
			}
		case "closed":
			if _, ok := m[k].(bool); !ok {
				return false
			}
		}
	}
	return true
}

func extractBSONInt64(v bson.RawValue) (int64, bool) {
	if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
		return 0, false
	}
	return v.AsInt64OK()
}

func encodeGuildCreate(id int64, create bson.M) (bson.Raw, int64, error) {
	if !validGuildFields(create, true) || create["closed"] == true {
		return nil, 0, errGuildInvalid
	}
	doc := maps.Clone(create)
	if _, ok := doc["_id"]; !ok {
		doc["_id"] = id
	}
	if _, ok := doc["version"]; !ok {
		doc["version"] = int64(0)
	}
	if _, ok := doc["closed"]; !ok {
		doc["closed"] = false
	}
	encoded, err := bson.Marshal(doc)
	if err != nil {
		return nil, 0, err
	}
	raw := bson.Raw(encoded)
	gotID, ok := extractBSONInt64(raw.Lookup("_id"))
	if !ok || gotID != id {
		return nil, 0, errGuildInvalid
	}
	ver, ok := extractBSONInt64(raw.Lookup("version"))
	if !ok || ver < 0 {
		return nil, 0, errGuildInvalid
	}
	closedVal, ok := raw.Lookup("closed").BooleanOK()
	if !ok || closedVal {
		return nil, 0, errGuildInvalid
	}
	elems, err := raw.Elements()
	if err != nil {
		return nil, 0, err
	}
	normalized := make(bson.D, 0, len(elems))
	for _, el := range elems {
		k := el.Key()
		if k == "_id" || k == "version" || k == "closed" {
			continue
		}
		normalized = append(normalized, bson.E{Key: k, Value: el.Value()})
	}
	normalized = append(normalized,
		bson.E{Key: "_id", Value: id},
		bson.E{Key: "version", Value: ver},
		bson.E{Key: "closed", Value: false},
	)
	out, err := bson.Marshal(normalized)
	if err != nil {
		return nil, 0, err
	}
	return bson.Raw(out), ver, nil
}

func mergeGuildSave(existing bson.Raw, id, nextVersion int64, setRaw bson.Raw) (bson.Raw, bool, error) {
	setElems, err := setRaw.Elements()
	if err != nil {
		return nil, false, err
	}
	updates := make(map[string]bson.RawValue, len(setElems))
	nextClosed := false
	for _, el := range setElems {
		k := el.Key()
		v := el.Value()
		if k == "closed" {
			b, ok := v.BooleanOK()
			if !ok {
				return nil, false, errGuildInvalid
			}
			if nextVersion == 1 && b {
				return nil, false, errGuildInvalid
			}
			nextClosed = b
		}
		updates[k] = v
	}

	curElems, err := existing.Elements()
	if err != nil {
		return nil, false, err
	}
	merged := make(bson.D, 0, len(curElems)+len(setElems)+3)
	for _, el := range curElems {
		k := el.Key()
		if k == "_id" || k == "version" || k == "closed" {
			continue
		}
		if _, replaced := updates[k]; replaced {
			continue
		}
		merged = append(merged, bson.E{Key: k, Value: el.Value()})
	}
	for _, el := range setElems {
		k := el.Key()
		if k == "_id" || k == "version" || k == "closed" {
			continue
		}
		merged = append(merged, bson.E{Key: k, Value: el.Value()})
	}
	merged = append(merged,
		bson.E{Key: "_id", Value: id},
		bson.E{Key: "version", Value: nextVersion},
		bson.E{Key: "closed", Value: nextClosed},
	)
	out, err := bson.Marshal(merged)
	if err != nil {
		return nil, false, err
	}
	return bson.Raw(out), nextClosed, nil
}

func verifyGuildRelease(guildID int64, bootID string, ev guildReleaseEvent) error {
	if bootID == "" || ev.BootID != bootID {
		return fmt.Errorf("unexpected guild release boot: got %q want %q", ev.BootID, bootID)
	}
	if ev.ID != guildID || ev.Epoch <= 0 || ev.ActivationID == "" || ev.Version < 0 {
		return fmt.Errorf("unexpected guild release header: id=%d epoch=%d version=%d activation=%q",
			ev.ID, ev.Epoch, ev.Version, ev.ActivationID)
	}
	if len(ev.Raw) == 0 {
		return errors.New("guild release missing BSON snapshot")
	}
	rawID, ok := extractBSONInt64(ev.Raw.Lookup("_id"))
	if !ok || rawID != guildID {
		return fmt.Errorf("guild release snapshot _id mismatch: got %d want %d", rawID, guildID)
	}
	rawVer, ok := extractBSONInt64(ev.Raw.Lookup("version"))
	if !ok || rawVer != ev.Version {
		return fmt.Errorf("guild release snapshot version mismatch: event=%d raw=%d", ev.Version, rawVer)
	}
	return nil
}

func verifyGuildSaved(
	guildID int64,
	bootID string,
	snap guildSnapshot,
	audit guildStoreAudit,
	roomAudit directoryAudit,
) error {
	if bootID == "" {
		return errors.New("empty boot ID")
	}
	if audit.Held {
		return errors.New("guild ownership still held after drain")
	}
	if roomAudit.Held {
		return errors.New("room ownership still held after drain")
	}
	if len(roomAudit.Releases) != len(roomAudit.Acquires) {
		return fmt.Errorf("unreleased room acquisitions after drain: acquires=%d releases=%d",
			len(roomAudit.Acquires), len(roomAudit.Releases))
	}
	if snap.ID != guildID || snap.Closed || snap.Version <= 0 || len(snap.Raw) == 0 {
		return fmt.Errorf("unexpected saved guild header: id=%d closed=%t version=%d raw=%d",
			snap.ID, snap.Closed, snap.Version, len(snap.Raw))
	}
	rawID, ok := extractBSONInt64(snap.Raw.Lookup("_id"))
	if !ok || rawID != guildID {
		return fmt.Errorf("saved guild BSON _id mismatch: got %d want %d", rawID, guildID)
	}
	rawVer, ok := extractBSONInt64(snap.Raw.Lookup("version"))
	if !ok || rawVer != snap.Version {
		return fmt.Errorf("saved guild BSON version mismatch: snap=%d raw=%d", snap.Version, rawVer)
	}
	if len(audit.Acquires) == 0 || len(audit.Saves) == 0 {
		return fmt.Errorf("incomplete guild lifecycle: acquires=%d saves=%d", len(audit.Acquires), len(audit.Saves))
	}
	if len(audit.Releases) != len(audit.Acquires) {
		return fmt.Errorf("guild release count mismatch: acquires=%d releases=%d",
			len(audit.Acquires), len(audit.Releases))
	}

	if err := verifyGuildGenerations(guildID, bootID, audit); err != nil {
		return err
	}
	if err := verifyGuildSaves(guildID, bootID, audit); err != nil {
		return err
	}
	lastSave := audit.Saves[len(audit.Saves)-1]
	lastRel := audit.Releases[len(audit.Releases)-1]
	if lastSave.Version != snap.Version || lastRel.Version != snap.Version {
		return fmt.Errorf("guild final version mismatch: snap=%d lastSave=%d lastRelease=%d",
			snap.Version, lastSave.Version, lastRel.Version)
	}
	return nil
}

func verifyGuildGenerations(guildID int64, bootID string, audit guildStoreAudit) error {
	seenActs := make(map[string]struct{}, len(audit.Acquires))
	var prevRelSeq uint64
	for i := range audit.Acquires {
		acq := audit.Acquires[i]
		rel := audit.Releases[i]
		wantEpoch := int64(i + 1)
		if acq.ID != guildID || acq.BootID != bootID || acq.Epoch != wantEpoch || acq.ActivationID == "" {
			return fmt.Errorf("unexpected guild acquisition %d: %+v", i, acq)
		}
		if _, dup := seenActs[acq.ActivationID]; dup {
			return fmt.Errorf("reused guild activation ID %q", acq.ActivationID)
		}
		seenActs[acq.ActivationID] = struct{}{}
		if err := verifyGuildRelease(guildID, bootID, rel); err != nil {
			return fmt.Errorf("invalid guild release %d: %w", i, err)
		}
		if rel.Epoch != wantEpoch || rel.ActivationID != acq.ActivationID {
			return fmt.Errorf("guild release %d does not match acquisition: acq=%+v rel=%+v", i, acq, rel)
		}
		if acq.Seq <= prevRelSeq || acq.Seq >= rel.Seq {
			return fmt.Errorf("out-of-order guild lifecycle at generation %d: prevRel=%d acq=%d rel=%d",
				wantEpoch, prevRelSeq, acq.Seq, rel.Seq)
		}
		prevRelSeq = rel.Seq
	}
	return nil
}

func verifyGuildSaves(guildID int64, bootID string, audit guildStoreAudit) error {
	var prevVer int64
	for _, sv := range audit.Saves {
		if sv.ID != guildID || sv.BootID != bootID || sv.Epoch <= 0 || int(sv.Epoch) > len(audit.Acquires) {
			return fmt.Errorf("unexpected guild save header: %+v", sv)
		}
		idx := int(sv.Epoch - 1)
		acq := audit.Acquires[idx]
		rel := audit.Releases[idx]
		if sv.ActivationID != acq.ActivationID || sv.Seq <= acq.Seq || sv.Seq >= rel.Seq {
			return fmt.Errorf("guild save outside generation window: save=%+v acq=%+v rel=%+v", sv, acq, rel)
		}
		if sv.Version <= prevVer {
			return fmt.Errorf("non-monotonic guild save version: prev=%d got=%d", prevVer, sv.Version)
		}
		prevVer = sv.Version
	}
	return nil
}
