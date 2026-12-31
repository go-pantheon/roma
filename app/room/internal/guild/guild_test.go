package guild

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type decodedReply struct {
	version    byte
	code       byte
	snapshotV  int64
	role       byte
	members    []Participant
	applicants []Participant
}

func decodeReplyForTest(t *testing.T, raw []byte) decodedReply {
	t.Helper()
	require.GreaterOrEqual(t, len(raw), 2)
	out := decodedReply{version: raw[0], code: raw[1]}
	require.Equal(t, WireVersion, out.version)
	if out.code != CodeOK {
		require.Len(t, raw, 2, "non-OK reply must be strictly 2 bytes")
		return out
	}
	require.GreaterOrEqual(t, len(raw), 13)
	out.snapshotV = int64(binary.BigEndian.Uint64(raw[2:10]))
	require.Positive(t, out.snapshotV)
	out.role = raw[10]
	mCount := int(raw[11])
	off := 12
	require.GreaterOrEqual(t, len(raw), off+16*mCount+1)
	for range mCount {
		uid := int64(binary.BigEndian.Uint64(raw[off : off+8]))
		sid := int64(binary.BigEndian.Uint64(raw[off+8 : off+16]))
		out.members = append(out.members, Participant{UID: uid, SID: sid})
		off += 16
	}
	aCount := int(raw[off])
	off++
	require.Equal(t, off+16*aCount, len(raw))
	for range aCount {
		uid := int64(binary.BigEndian.Uint64(raw[off : off+8]))
		sid := int64(binary.BigEndian.Uint64(raw[off+8 : off+16]))
		out.applicants = append(out.applicants, Participant{UID: uid, SID: sid})
		off += 16
	}
	return out
}

func approvePayload(uid int64) []byte {
	out := make([]byte, 9)
	out[0] = WireVersion
	binary.BigEndian.PutUint64(out[1:9], uint64(uid))
	return out
}

func TestProtocolEncodeDecodeAndVisibility(t *testing.T) {
	t.Parallel()

	// Request validation
	for _, seq := range []int32{SeqCreate, SeqApply, SeqDetail} {
		target, ok := decodeRequest(seq, []byte{1})
		require.True(t, ok)
		require.Zero(t, target)
		for _, bad := range [][]byte{nil, {}, {0}, {2}, {1, 0}, approvePayload(18)} {
			_, ok := decodeRequest(seq, bad)
			require.False(t, ok, "seq=%d bad=%x", seq, bad)
		}
	}

	target, ok := decodeRequest(SeqApprove, approvePayload(18))
	require.True(t, ok)
	require.Equal(t, int64(18), target)
	for _, bad := range [][]byte{
		nil, {}, {1}, {1, 0, 0, 0, 0, 0, 0, 0},
		approvePayload(0), approvePayload(-1),
		append([]byte{2}, approvePayload(18)[1:]...),
		append(approvePayload(18), 0),
	} {
		_, ok := decodeRequest(SeqApprove, bad)
		require.False(t, ok, "approve bad=%x", bad)
	}
	_, ok = decodeRequest(105, []byte{1})
	require.False(t, ok)

	// Error encoding strictly 2 bytes
	for _, code := range []byte{CodeForbidden, CodeConflict, CodeFull, CodeNotFound, CodeUnavailable, CodeInvalid} {
		raw := encodeError(code)
		require.Equal(t, []byte{1, code}, raw)
		dec := decodeReplyForTest(t, raw)
		require.Equal(t, code, dec.code)
	}

	// Visibility rules across all 4 roles
	state := State{
		ID:      72,
		Version: 4,
		Leader:  17,
		Members: []Participant{
			{UID: 17, SID: 1},
			{UID: 18, SID: 2},
		},
		Applicants: []Participant{
			{UID: 19, SID: 3},
		},
	}

	leaderView := decodeReplyForTest(t, encodeOK(state, 17))
	require.Equal(t, CodeOK, leaderView.code)
	require.Equal(t, int64(4), leaderView.snapshotV)
	require.Equal(t, RoleLeader, leaderView.role)
	require.Equal(t, state.Members, leaderView.members)
	require.Equal(t, state.Applicants, leaderView.applicants)

	memberView := decodeReplyForTest(t, encodeOK(state, 18))
	require.Equal(t, RoleMember, memberView.role)
	require.Equal(t, state.Members, memberView.members)
	require.Empty(t, memberView.applicants)

	applicantView := decodeReplyForTest(t, encodeOK(state, 19))
	require.Equal(t, RoleApplicant, applicantView.role)
	require.Empty(t, applicantView.members)
	require.Empty(t, applicantView.applicants)

	visitorView := decodeReplyForTest(t, encodeOK(state, 99))
	require.Equal(t, RoleVisitor, visitorView.role)
	require.Empty(t, visitorView.members)
	require.Empty(t, visitorView.applicants)
}

func TestStatePrecedenceAndLimits(t *testing.T) {
	t.Parallel()

	// Create from v0 -> v1 (via caller commit)
	s := State{ID: 72, Version: 0}
	next, changed, code := s.applyCreate(17, 1)
	require.Equal(t, CodeOK, code)
	require.True(t, changed)
	next.Version = 1
	s = next

	// Same leader create retry -> idempotent OK, no write
	_, changed, code = s.applyCreate(17, 9)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// Other user create -> Conflict
	_, changed, code = s.applyCreate(18, 2)
	require.Equal(t, CodeConflict, code)
	require.False(t, changed)

	// Leader apply -> idempotent OK, no write
	_, changed, code = s.applyApply(17, 1)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// Fill 32 pending applicants
	for i := range int64(MaxApplicants) {
		uid := 100 + i
		sid := 2 + (i % 5)
		next, changed, code = s.applyApply(uid, sid)
		require.Equal(t, CodeOK, code)
		require.True(t, changed)
		next.Version = s.Version + 1
		s = next
	}
	require.Len(t, s.Applicants, MaxApplicants)

	// Duplicate pending applicant when queue is at 32 -> priority idempotent OK, no write
	_, changed, code = s.applyApply(100, 99)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// 33rd new applicant -> CodeFull
	_, changed, code = s.applyApply(999, 2)
	require.Equal(t, CodeFull, code)
	require.False(t, changed)

	// Non-leader approve -> Forbidden FIRST (even for nonexistent or member target)
	for _, target := range []int64{17, 100, 999} {
		_, changed, code = s.applyApprove(100, target)
		require.Equal(t, CodeForbidden, code)
		require.False(t, changed)
	}

	// Leader approves nonexistent target -> NotFound
	_, changed, code = s.applyApprove(17, 999)
	require.Equal(t, CodeNotFound, code)
	require.False(t, changed)

	// Leader approves UID 100 -> promoted to 2nd member (guild now full), remaining 31 applicants preserved
	next, changed, code = s.applyApprove(17, 100)
	require.Equal(t, CodeOK, code)
	require.True(t, changed)
	next.Version = s.Version + 1
	s = next
	require.Equal(t, []Participant{{UID: 17, SID: 1}, {UID: 100, SID: 2}}, s.Members)
	require.Len(t, s.Applicants, MaxApplicants-1)

	// Full guild: member apply -> idempotent OK, no write
	_, changed, code = s.applyApply(100, 2)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// Full guild: existing pending applicant apply -> idempotent OK, no write
	_, changed, code = s.applyApply(101, 3)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// Full guild: new applicant -> CodeFull
	_, changed, code = s.applyApply(888, 2)
	require.Equal(t, CodeFull, code)
	require.False(t, changed)

	// Full guild: leader re-approving existing member -> idempotent OK, no write
	_, changed, code = s.applyApprove(17, 100)
	require.Equal(t, CodeOK, code)
	require.False(t, changed)

	// Full guild: leader approving remaining pending applicant -> CodeFull, applicants preserved
	_, changed, code = s.applyApprove(17, 101)
	require.Equal(t, CodeFull, code)
	require.False(t, changed)
	require.Len(t, s.Applicants, MaxApplicants-1)
}

func TestDecodeGuildValidation(t *testing.T) {
	t.Parallel()

	mustMarshal := func(m bson.M) bson.Raw {
		t.Helper()
		raw, err := bson.Marshal(m)
		require.NoError(t, err)
		return raw
	}

	// Valid v0 reservation without ownership subdoc (demo memory store compatibility)
	s, err := decodeGuild(mustMarshal(bson.M{"_id": int64(72), "version": int64(0), "closed": false}), 72)
	require.NoError(t, err)
	require.Equal(t, State{ID: 72, Version: 0}, s)

	// Valid v1 committed guild without ownership subdoc
	s, err = decodeGuild(mustMarshal(bson.M{
		"_id":        int64(72),
		"version":    int64(1),
		"closed":     false,
		"leader":     int64(17),
		"members":    []Participant{{UID: 17, SID: 1}},
		"applicants": nil,
	}), 72)
	require.NoError(t, err)
	require.Equal(t, int64(17), s.Leader)
	require.Equal(t, []Participant{{UID: 17, SID: 1, Role: RoleLeader}}, s.Members)
	require.Nil(t, s.Applicants)

	// Closed tombstone returns ownership.ErrClosed
	_, err = decodeGuild(mustMarshal(bson.M{"_id": int64(72), "version": int64(1), "closed": true}), 72)
	require.ErrorIs(t, err, ownership.ErrClosed)

	// Corrupt snapshots rejected
	for _, bad := range []bson.M{
		{"_id": int64(71), "version": int64(0), "closed": false},
		{"_id": int64(72), "version": int64(-1), "closed": false},
		{"_id": int64(72), "version": int64(0)},
		{"_id": int64(72), "version": int64(0), "closed": false, "leader": int64(17)},
		{"_id": int64(72), "version": int64(0), "closed": false, "ownership": bson.M{"commit": "abc"}},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(0), "members": []Participant{{UID: 17, SID: 1}}, "applicants": nil},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(17), "members": []Participant{{UID: 18, SID: 1}}, "applicants": nil},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(17), "members": []Participant{{UID: 17, SID: 0}}, "applicants": nil},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(17), "members": []Participant{{UID: 17, SID: 1}, {UID: 17, SID: 2}}, "applicants": nil},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(17), "members": []Participant{{UID: 17, SID: 1}}, "applicants": []Participant{{UID: 17, SID: 2}}},
		{"_id": int64(72), "version": int64(1), "closed": false, "leader": int64(17), "members": []Participant{{UID: 17, SID: 1}, {UID: 18, SID: 2}, {UID: 19, SID: 3}}, "applicants": nil},
	} {
		_, err := decodeGuild(mustMarshal(bad), 72)
		require.Error(t, err)
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestEnabledAndNewProductionGuards(t *testing.T) {
	t.Run("unset disabled", func(t *testing.T) {
		t.Setenv(EnvEnabled, "0")
		require.NoError(t, os.Unsetenv(EnvEnabled))
		rt, cleanup, err := NewProduction(nil, nil)
		require.NoError(t, err)
		require.Nil(t, rt)
		require.NotNil(t, cleanup)
		cleanup()
	})

	t.Run("zero disabled", func(t *testing.T) {
		t.Setenv(EnvEnabled, "0")
		rt, cleanup, err := NewProduction(nil, nil)
		require.NoError(t, err)
		require.Nil(t, rt)
		require.NotNil(t, cleanup)
		cleanup()
	})

	for _, bad := range []string{"", "true", " 1", "1 ", "2", "yes"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			t.Setenv(EnvEnabled, bad)
			rt, cleanup, err := NewProduction(nil, nil)
			require.Error(t, err)
			require.Nil(t, rt)
			require.Nil(t, cleanup)
		})
	}

	t.Run("enabled missing mongo or node rejected", func(t *testing.T) {
		t.Setenv(EnvEnabled, "1")
		t.Setenv(EnvCollectionUUID, "0123456789abcdef0123456789abcdef")
		rt, cleanup, err := NewProduction(nil, nil)
		require.Error(t, err)
		require.Nil(t, rt)
		require.Nil(t, cleanup)
	})

	for _, badUUID := range []string{
		"",
		"00000000000000000000000000000000",
		"0123456789ABCDEF0123456789ABCDEF",
		"0123456789abcdef",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
	} {
		t.Run("bad_uuid_"+badUUID, func(t *testing.T) {
			t.Setenv(EnvCollectionUUID, badUUID)
			_, err := expectedUUID()
			require.Error(t, err)
		})
	}

	t.Run("valid uuid", func(t *testing.T) {
		t.Setenv(EnvCollectionUUID, "0123456789abcdef0123456789abcdef")
		got, err := expectedUUID()
		require.NoError(t, err)
		require.Equal(t, [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}, got)
	})
}

func TestMongoCollectionAndIndexVerification(t *testing.T) {
	t.Parallel()

	want := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	emptyOpts, err := bson.Marshal(bson.D{})
	require.NoError(t, err)
	nonEmptyOpts, err := bson.Marshal(bson.D{{Key: "capped", Value: true}})
	require.NoError(t, err)

	validSpec := mongo.CollectionSpecification{
		Name:    CollectionName,
		Type:    "collection",
		Options: emptyOpts,
		UUID:    &bson.Binary{Subtype: 4, Data: want[:]},
	}
	require.NoError(t, verifySpecs([]mongo.CollectionSpecification{validSpec}, want))

	// Counterexamples for collection specs
	wrongName := validSpec
	wrongName.Name = "spaces"
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{wrongName}, want))

	require.Error(t, verifySpecs(nil, want))
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{validSpec, validSpec}, want))

	withOpts := validSpec
	withOpts.Options = nonEmptyOpts
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{withOpts}, want))

	readOnlySpec := validSpec
	readOnlySpec.ReadOnly = true
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{readOnlySpec}, want))

	viewSpec := validSpec
	viewSpec.Type = "view"
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{viewSpec}, want))

	wrongSubtype := validSpec
	wrongSubtype.UUID = &bson.Binary{Subtype: 3, Data: want[:]}
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{wrongSubtype}, want))

	otherUUID := want
	otherUUID[0] = 99
	require.Error(t, verifySpecs([]mongo.CollectionSpecification{validSpec}, otherUUID))

	// Index validation
	mustRaw := func(d bson.D) bson.Raw {
		t.Helper()
		b, err := bson.Marshal(d)
		require.NoError(t, err)
		return b
	}
	validID := mustRaw(bson.D{
		{Key: "v", Value: int32(2)},
		{Key: "key", Value: bson.D{{Key: "_id", Value: int32(1)}}},
		{Key: "name", Value: "_id_"},
	})
	require.True(t, validGuildIndexes([]bson.Raw{validID}))

	extraIdx := mustRaw(bson.D{
		{Key: "v", Value: int32(2)},
		{Key: "key", Value: bson.D{{Key: "leader", Value: int32(1)}}},
		{Key: "name", Value: "leader_1"},
	})
	require.False(t, validGuildIndexes(nil))
	require.True(t, validGuildIndexes([]bson.Raw{validID, extraIdx}))
	require.False(t, validGuildIndexes([]bson.Raw{validID, validID}))
	require.False(t, validGuildIndexes([]bson.Raw{extraIdx}))

	descID := mustRaw(bson.D{
		{Key: "v", Value: int32(2)},
		{Key: "key", Value: bson.D{{Key: "_id", Value: int32(-1)}}},
		{Key: "name", Value: "_id_"},
	})
	require.False(t, validGuildIndexes([]bson.Raw{descID}))
}
