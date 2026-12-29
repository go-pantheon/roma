package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/go-pantheon/roma/app/room/internal/guild"
	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type testGuildMember struct {
	UID int64 `bson:"uid"`
	SID int64 `bson:"sid"`
}

type testGuildDoc struct {
	ID         int64             `bson:"_id"`
	Version    int64             `bson:"version"`
	Closed     bool              `bson:"closed"`
	Leader     int64             `bson:"leader"`
	Members    []testGuildMember `bson:"members"`
	Applicants []testGuildMember `bson:"applicants"`
	Note       string            `bson:"note"`
}

func decodeTestGuildDoc(t *testing.T, raw bson.Raw) testGuildDoc {
	t.Helper()
	var doc testGuildDoc
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal guild raw: %v", err)
	}
	return doc
}

func TestMemoryGuildStoreAcquireValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-g1")
	store := newMemoryGuildStore(guildDemoID, node)

	if _, _, err := store.Acquire(ctx, guildDemoID, nil); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire missing = %v, want ErrMissing", err)
	}
	if _, _, err := store.Acquire(ctx, guildDemoID+1, bson.M{"_id": guildDemoID + 1, "version": int64(0)}); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire wrong id = %v, want ErrMissing", err)
	}
	if _, _, err := store.Acquire(ctx, 0, bson.M{"version": int64(0)}); !errors.Is(err, errGuildInvalid) {
		t.Fatalf("acquire zero id = %v, want errGuildInvalid", err)
	}

	invalidCreates := []struct {
		name   string
		create bson.M
	}{
		{name: "mismatched_id", create: bson.M{"_id": int64(73), "version": int64(0)}},
		{name: "negative_version", create: bson.M{"_id": guildDemoID, "version": int64(-1)}},
		{name: "string_version", create: bson.M{"_id": guildDemoID, "version": "0"}},
		{name: "closed_true", create: bson.M{"_id": guildDemoID, "version": int64(0), "closed": true}},
		{name: "closed_nonbool", create: bson.M{"_id": guildDemoID, "version": int64(0), "closed": 1}},
		{name: "reserved_ownership", create: bson.M{"ownership": bson.M{"epoch": 1}}},
		{name: "dollar_key", create: bson.M{"$set": 1}},
		{name: "dotted_key", create: bson.M{"a.b": 1}},
		{name: "empty_key", create: bson.M{"": 1}},
	}
	for _, tc := range invalidCreates {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newMemoryGuildStore(guildDemoID, newLocalNode("boot-g1-"+tc.name))
			if _, _, err := st.Acquire(t.Context(), guildDemoID, tc.create); !errors.Is(err, errGuildInvalid) {
				t.Fatalf("create %s = %v, want errGuildInvalid", tc.name, err)
			}
			if _, err := st.Load(guildDemoID); !errors.Is(err, ownership.ErrMissing) {
				t.Fatalf("load after rejected create %s = %v, want ErrMissing", tc.name, err)
			}
		})
	}
}

func TestMemoryGuildStoreFencingMergeAndReleaseNotify(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-g2")
	store := newMemoryGuildStore(guildDemoID, node)

	tok1, raw0, err := store.Acquire(ctx, guildDemoID, bson.M{
		"_id":     guildDemoID,
		"version": int64(0),
		"closed":  false,
		"note":    "initial",
	})
	if err != nil {
		t.Fatalf("acquire create: %v", err)
	}
	if tok1.Epoch != 1 || tok1.BootID != "boot-g2" || tok1.ActivationID == "" {
		t.Fatalf("unexpected token: %+v", tok1)
	}
	if !store.Valid(tok1) || !store.Held() {
		t.Fatal("expected valid held token")
	}
	d0 := decodeTestGuildDoc(t, raw0)
	if d0.ID != guildDemoID || d0.Version != 0 || d0.Closed || d0.Note != "initial" {
		t.Fatalf("unexpected initial doc: %+v", d0)
	}
	// Version 0 reservation is uncommitted and must not count as saved.
	if _, err := store.Load(guildDemoID); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("load v0 = %v, want ErrMissing", err)
	}

	// Double acquire while held must return OwnedError.
	var owned *ownership.OwnedError
	if _, _, err := store.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID}); !errors.As(err, &owned) || owned.BootID != "boot-g2" {
		t.Fatalf("double acquire = %v, want OwnedError(boot-g2)", err)
	}

	// Invalid set keys and fencing errors must be rejected without mutating state.
	for _, badSet := range []bson.M{
		nil,
		{"_id": guildDemoID},
		{"id": guildDemoID},
		{"version": int64(1)},
		{"ownership": bson.M{}},
		{"$inc": 1},
		{"a.b": 1},
		{"closed": "yes"},
		{"closed": true}, // cannot close uncommitted v0
	} {
		if err := store.Save(ctx, guildDemoID, tok1, 0, badSet); !errors.Is(err, errGuildInvalid) {
			t.Fatalf("save invalid %v = %v, want errGuildInvalid", badSet, err)
		}
	}
	if err := store.Save(ctx, guildDemoID+1, tok1, 0, bson.M{"leader": int64(17)}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong id = %v, want ErrFenced", err)
	}
	badTok := tok1
	badTok.ActivationID = "wrong"
	if err := store.Save(ctx, guildDemoID, badTok, 0, bson.M{"leader": int64(17)}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong token = %v, want ErrFenced", err)
	}
	if err := store.Save(ctx, guildDemoID, tok1, 1, bson.M{"leader": int64(17)}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong version = %v, want ErrFenced", err)
	}

	// Valid save 0 -> 1 preserves untouched fields ("note") and freezes caller slices.
	members := []testGuildMember{{UID: 17, SID: 1}}
	if err := store.Save(ctx, guildDemoID, tok1, 0, bson.M{
		"leader":  int64(17),
		"members": members,
	}); err != nil {
		t.Fatalf("save 0->1: %v", err)
	}
	members[0].UID = 999

	// Stale version 0 must be fenced; version 1 -> 2 merges applicants while keeping leader & note.
	if err := store.Save(ctx, guildDemoID, tok1, 0, bson.M{"leader": int64(18)}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save stale version = %v, want ErrFenced", err)
	}
	if err := store.Save(ctx, guildDemoID, tok1, 1, bson.M{
		"applicants": []testGuildMember{{UID: 18, SID: 2}, {UID: 19, SID: 3}},
	}); err != nil {
		t.Fatalf("save 1->2: %v", err)
	}

	// Release rejects wrong version/id/token and notifies ReleaseErr without dropping ownership.
	if err := store.Release(ctx, guildDemoID, tok1, 1); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release stale version = %v, want ErrFenced", err)
	}
	select {
	case err := <-store.ReleaseErr():
		if !errors.Is(err, ownership.ErrFenced) {
			t.Fatalf("releaseErr = %v, want ErrFenced", err)
		}
	default:
		t.Fatal("expected ReleaseErr notification")
	}
	if !store.Held() {
		t.Fatal("failed release must keep ownership held")
	}

	// Valid release notifies Releases channel with matching version and snapshot.
	if err := store.Release(ctx, guildDemoID, tok1, 2); err != nil {
		t.Fatalf("release 1: %v", err)
	}
	if store.Valid(tok1) || store.Held() {
		t.Fatal("token must be invalid after release")
	}
	checkGuildSecondGeneration(t, store, tok1)
}

func checkGuildSecondGeneration(t *testing.T, store *memoryGuildStore, tok1 ownership.Token) {
	t.Helper()
	ctx := t.Context()
	var rel1 guildReleaseEvent
	select {
	case rel1 = <-store.Releases():
	default:
		t.Fatal("expected release notification on Releases()")
	}
	if err := verifyGuildRelease(guildDemoID, "boot-g2", rel1); err != nil {
		t.Fatalf("verifyGuildRelease: %v", err)
	}
	dRel := decodeTestGuildDoc(t, rel1.Raw)
	if dRel.ID != guildDemoID || dRel.Version != 2 || dRel.Leader != 17 || dRel.Note != "initial" ||
		len(dRel.Members) != 1 || dRel.Members[0].UID != 17 || len(dRel.Applicants) != 2 {
		t.Fatalf("unexpected released doc: %+v", dRel)
	}

	// Second generation re-acquires existing document (even if create is non-nil) without overwriting fields.
	tok2, raw2, err := store.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID, "note": "overwrite-attempt"})
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if tok2.Epoch != 2 || tok2.ActivationID == tok1.ActivationID {
		t.Fatalf("unexpected second token: %+v", tok2)
	}
	d2 := decodeTestGuildDoc(t, raw2)
	if d2.Version != 2 || d2.Note != "initial" || d2.Leader != 17 {
		t.Fatalf("second acquire corrupted stored doc: %+v", d2)
	}
	// Mutating returned BSON raw bytes must not mutate stored raw bytes.
	raw2[0] ^= 0xff

	// Stale epoch token must be fenced; epoch 2 save advances version 2 -> 3.
	if err := store.Save(ctx, guildDemoID, tok1, 2, bson.M{"note": "stale"}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("stale token save = %v, want ErrFenced", err)
	}
	if err := store.Save(ctx, guildDemoID, tok2, 2, bson.M{
		"members":    []testGuildMember{{UID: 17, SID: 1}, {UID: 18, SID: 2}},
		"applicants": []testGuildMember{{UID: 19, SID: 3}},
	}); err != nil {
		t.Fatalf("save 2->3: %v", err)
	}
	if err := store.Release(ctx, guildDemoID, tok2, 3); err != nil {
		t.Fatalf("release 2: %v", err)
	}
	rel2 := <-store.Releases()
	if rel2.Epoch != 2 || rel2.Version != 3 {
		t.Fatalf("unexpected second release: %+v", rel2)
	}

	snap, err := store.Load(guildDemoID)
	if err != nil {
		t.Fatalf("load final: %v", err)
	}
	if err := verifyGuildSaved(guildDemoID, "boot-g2", snap, store.Audit(), directoryAudit{}); err != nil {
		t.Fatalf("verifyGuildSaved failed: %v", err)
	}
	dFinal := decodeTestGuildDoc(t, snap.Raw)
	if dFinal.Version != 3 || dFinal.Note != "initial" || len(dFinal.Members) != 2 || len(dFinal.Applicants) != 1 {
		t.Fatalf("unexpected final doc: %+v", dFinal)
	}
}

func TestMemoryGuildStoreTombstoneRetireAndCancel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-g3")
	store := newMemoryGuildStore(guildDemoID, node)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := store.Acquire(canceled, guildDemoID, bson.M{"_id": guildDemoID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire canceled = %v, want context.Canceled", err)
	}

	tok, _, err := store.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID, "version": int64(0)})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := store.Save(ctx, guildDemoID, tok, 0, bson.M{"leader": int64(17)}); err != nil {
		t.Fatalf("save 0->1: %v", err)
	}
	if err := store.Save(ctx, guildDemoID, tok, 1, bson.M{"closed": true}); err != nil {
		t.Fatalf("save close: %v", err)
	}
	if err := store.Save(ctx, guildDemoID, tok, 2, bson.M{"leader": int64(18)}); !errors.Is(err, ownership.ErrClosed) {
		t.Fatalf("save on closed = %v, want ErrClosed", err)
	}
	if err := store.Release(ctx, guildDemoID, tok, 2); err != nil {
		t.Fatalf("release closed: %v", err)
	}
	if _, raw, err := store.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID}); !errors.Is(err, ownership.ErrClosed) || len(raw) == 0 {
		t.Fatalf("acquire closed = (%v, len=%d), want ErrClosed with raw", err, len(raw))
	}

	// Retired node fences all operations.
	node2 := newLocalNode("boot-g4")
	store2 := newMemoryGuildStore(guildDemoID, node2)
	tok2, _, err := store2.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID})
	if err != nil {
		t.Fatalf("acquire store2: %v", err)
	}
	node2.Retire()
	if store2.Valid(tok2) {
		t.Fatal("retired node must invalidate token")
	}
	if err := store2.Save(ctx, guildDemoID, tok2, 0, bson.M{"leader": int64(17)}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save after retire = %v, want ErrFenced", err)
	}
	if err := store2.Release(ctx, guildDemoID, tok2, 0); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release after retire = %v, want ErrFenced", err)
	}
	if _, _, err := store2.Acquire(ctx, guildDemoID, bson.M{"_id": guildDemoID}); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("acquire after retire = %v, want ErrFenced", err)
	}
}

func TestVerifyGuildSavedNegativeCases(t *testing.T) {
	t.Parallel()
	makeFixture := func() (guildSnapshot, guildStoreAudit, directoryAudit) {
		raw, err := bson.Marshal(bson.D{
			{Key: "_id", Value: guildDemoID},
			{Key: "version", Value: int64(4)},
			{Key: "closed", Value: false},
		})
		if err != nil {
			t.Fatalf("marshal fixture: %v", err)
		}
		raw3, err := bson.Marshal(bson.D{
			{Key: "_id", Value: guildDemoID},
			{Key: "version", Value: int64(3)},
			{Key: "closed", Value: false},
		})
		if err != nil {
			t.Fatalf("marshal fixture v3: %v", err)
		}
		snap := guildSnapshot{ID: guildDemoID, Version: 4, Raw: raw}
		audit := guildStoreAudit{
			Acquires: []acquireRecord{
				{Seq: 1, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Create: true, Version: 0},
				{Seq: 6, ID: guildDemoID, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Create: false, Version: 3},
				{Seq: 9, ID: guildDemoID, Epoch: 3, BootID: "boot-1", ActivationID: "act-3", Create: false, Version: 4},
			},
			Saves: []saveRecord{
				{Seq: 2, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 1},
				{Seq: 3, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 2},
				{Seq: 4, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 3},
				{Seq: 7, ID: guildDemoID, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Version: 4},
			},
			Releases: []guildReleaseEvent{
				{Seq: 5, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "act-1", Version: 3, Raw: raw3},
				{Seq: 8, ID: guildDemoID, Epoch: 2, BootID: "boot-1", ActivationID: "act-2", Version: 4, Raw: raw},
				{Seq: 10, ID: guildDemoID, Epoch: 3, BootID: "boot-1", ActivationID: "act-3", Version: 4, Raw: raw},
			},
		}
		roomAudit := directoryAudit{
			Acquires: []acquireRecord{{Seq: 1, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "r-1"}},
			Releases: []releaseEvent{{Seq: 2, ID: guildDemoID, Epoch: 1, BootID: "boot-1", ActivationID: "r-1"}},
		}
		return snap, audit, roomAudit
	}

	snap, audit, roomAudit := makeFixture()
	if err := verifyGuildSaved(guildDemoID, "boot-1", snap, audit, roomAudit); err != nil {
		t.Fatalf("valid guild fixture rejected: %v", err)
	}

	cases := []struct {
		name  string
		alter func(*guildSnapshot, *guildStoreAudit, *directoryAudit)
	}{
		{name: "guild_held", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) { a.Held = true }},
		{name: "room_held", alter: func(_ *guildSnapshot, _ *guildStoreAudit, r *directoryAudit) { r.Held = true }},
		{name: "room_unreleased", alter: func(_ *guildSnapshot, _ *guildStoreAudit, r *directoryAudit) { r.Releases = nil }},
		{name: "closed_guild", alter: func(s *guildSnapshot, _ *guildStoreAudit, _ *directoryAudit) { s.Closed = true }},
		{name: "zero_version", alter: func(s *guildSnapshot, _ *guildStoreAudit, _ *directoryAudit) { s.Version = 0 }},
		{name: "no_saves", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) { a.Saves = nil }},
		{name: "missing_release", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) { a.Releases = a.Releases[:2] }},
		{name: "reused_activation", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) {
			a.Acquires[2].ActivationID = "act-1"
			a.Releases[2].ActivationID = "act-1"
		}},
		{name: "save_after_release", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) {
			a.Saves[3].Seq = 9
		}},
		{name: "non_monotonic_save_version", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) {
			a.Saves[2].Version = 2
		}},
		{name: "last_release_version_mismatch", alter: func(_ *guildSnapshot, a *guildStoreAudit, _ *directoryAudit) {
			a.Releases[2].Version = 3
		}},
		{name: "max_int64_overflow_guard", alter: func(s *guildSnapshot, _ *guildStoreAudit, _ *directoryAudit) {
			s.Version = math.MaxInt64
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, a, r := makeFixture()
			tc.alter(&s, &a, &r)
			if err := verifyGuildSaved(guildDemoID, "boot-1", s, a, r); err == nil {
				t.Fatalf("case %s unexpectedly passed", tc.name)
			}
		})
	}
}

func assertGuildExecOK(t *testing.T, b *guild.Binding, seq int32, payload []byte, wantVer int64) []byte {
	t.Helper()
	reply, err := b.Execute(t.Context(), seq, payload)
	if err != nil || len(reply) < 12 || reply[1] != guild.CodeOK || int64(binary.BigEndian.Uint64(reply[2:10])) != wantVer {
		t.Fatalf("exec seq=%d reply=(%x, %v), want ok v%d", seq, reply, err, wantVer)
	}
	return reply
}

func assertGuildExecCode(t *testing.T, b *guild.Binding, seq int32, payload []byte, wantCode byte) {
	t.Helper()
	reply, err := b.Execute(t.Context(), seq, payload)
	if err != nil || len(reply) != 2 || reply[1] != wantCode {
		t.Fatalf("exec seq=%d reply=(%x, %v), want code %d", seq, reply, err, wantCode)
	}
}

func TestMemoryGuildStoreWithRealGuildRuntime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-real-rt")
	store := newMemoryGuildStore(guildDemoID, node)

	// Stage 1: create guild 72 (UID 17 SID 1), cross-server apply 18/2 and 19/3,
	// verify unauthorized approve & duplicate idempotency, then drain (release v3).
	rt1 := guild.New(store, node)
	if _, err := rt1.Bind(ctx, guildDemoID, 18, 2, false); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("bind missing guild = %v, want ErrMissing", err)
	}
	b17, err := rt1.Bind(ctx, guildDemoID, 17, 1, true)
	if err != nil {
		t.Fatalf("bind create 17: %v", err)
	}
	assertGuildExecOK(t, b17, guild.SeqCreate, []byte{guild.WireVersion}, 1)
	b18, err := rt1.Bind(ctx, guildDemoID, 18, 2, false)
	if err != nil {
		t.Fatalf("bind 18: %v", err)
	}
	assertGuildExecOK(t, b18, guild.SeqApply, []byte{guild.WireVersion}, 2)
	assertGuildExecCode(t, b18, guild.SeqApprove, guildApproveData(18), guild.CodeForbidden)
	b19, err := rt1.Bind(ctx, guildDemoID, 19, 3, false)
	if err != nil {
		t.Fatalf("bind 19: %v", err)
	}
	assertGuildExecOK(t, b19, guild.SeqApply, []byte{guild.WireVersion}, 3)
	b19.Close()
	b18.Close()
	b17.Close()
	if err := rt1.DrainResult(); err != nil {
		t.Fatalf("rt1 drain: %v", err)
	}
	if rel1 := <-store.Releases(); rel1.Epoch != 1 || rel1.Version != 3 {
		t.Fatalf("stage 1 release = %+v, want epoch=1 version=3", rel1)
	}

	// Stage 2: cold reload, approve offline 18 (v4), approve 19 full, re-approve 18 idempotent.
	rt2 := guild.New(store, node)
	b17b, err := rt2.Bind(ctx, guildDemoID, 17, 1, false)
	if err != nil {
		t.Fatalf("bind stage 2: %v", err)
	}
	assertGuildExecOK(t, b17b, guild.SeqApprove, guildApproveData(18), 4)
	assertGuildExecCode(t, b17b, guild.SeqApprove, guildApproveData(19), guild.CodeFull)
	assertGuildExecOK(t, b17b, guild.SeqApprove, guildApproveData(18), 4)
	b17b.Close()
	if err := rt2.DrainResult(); err != nil {
		t.Fatalf("rt2 drain: %v", err)
	}
	if rel2 := <-store.Releases(); rel2.Epoch != 2 || rel2.Version != 4 {
		t.Fatalf("stage 2 release = %+v, want epoch=2 version=4", rel2)
	}

	// Stage 3: cold reload read-only verification.
	rt3 := guild.New(store, node)
	b17c, err := rt3.Bind(ctx, guildDemoID, 17, 1, false)
	if err != nil {
		t.Fatalf("bind stage 3: %v", err)
	}
	detail := assertGuildExecOK(t, b17c, guild.SeqDetail, []byte{guild.WireVersion}, 4)
	if detail[10] != guild.RoleLeader || detail[11] != 2 {
		t.Fatalf("detail stage 3 = %x, want leader with 2 members", detail)
	}
	b17c.Close()
	if err := rt3.DrainResult(); err != nil {
		t.Fatalf("rt3 drain: %v", err)
	}
	if rel3 := <-store.Releases(); rel3.Epoch != 3 || rel3.Version != 4 {
		t.Fatalf("stage 3 release = %+v, want epoch=3 version=4", rel3)
	}

	snap, err := store.Load(guildDemoID)
	if err != nil {
		t.Fatalf("load final guild: %v", err)
	}
	if snap.Version != 4 {
		t.Fatalf("final guild version = %d, want 4", snap.Version)
	}
	if err := verifyGuildSaved(guildDemoID, "boot-real-rt", snap, store.Audit(), directoryAudit{}); err != nil {
		t.Fatalf("verifyGuildSaved failed: %v", err)
	}
}
