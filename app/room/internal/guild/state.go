package guild

import (
	"fmt"
	"slices"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Participant identifies a guild member or applicant by globally unique UID and
// session-selected positive SID.
type Participant struct {
	UID int64 `bson:"uid"`
	SID int64 `bson:"sid"`
}

// State is the authoritative in-memory snapshot of one guild.
type State struct {
	ID         int64         `bson:"_id"`
	Version    int64         `bson:"version"`
	Closed     bool          `bson:"closed"`
	Leader     int64         `bson:"leader"`
	Members    []Participant `bson:"members"`
	Applicants []Participant `bson:"applicants"`
}

func (s State) clone() State {
	s.Members = slices.Clone(s.Members)
	s.Applicants = slices.Clone(s.Applicants)
	return s
}

func (s State) hasMember(uid int64) bool {
	return slices.ContainsFunc(s.Members, func(p Participant) bool { return p.UID == uid })
}

func (s State) applicantIndex(uid int64) int {
	return slices.IndexFunc(s.Applicants, func(p Participant) bool { return p.UID == uid })
}

func (s State) roleOf(uid int64) byte {
	if s.Leader == uid && s.hasMember(uid) {
		return RoleLeader
	}
	if s.hasMember(uid) {
		return RoleMember
	}
	if s.applicantIndex(uid) >= 0 {
		return RoleApplicant
	}
	return RoleVisitor
}

// applyCreate returns (nextState, changed, businessCode).
// Version 0 creates the guild with actor as leader; leader retries are
// idempotent OK with no write; any other caller gets CodeConflict.
func (s State) applyCreate(uid, sid int64) (State, bool, byte) {
	if s.Version == 0 {
		next := State{
			ID:      s.ID,
			Version: 0,
			Closed:  false,
			Leader:  uid,
			Members: []Participant{{UID: uid, SID: sid}},
		}
		return next, true, CodeOK
	}
	if s.Leader == uid {
		return s, false, CodeOK
	}
	return s, false, CodeConflict
}

// applyApply returns (nextState, changed, businessCode).
// Existing members and duplicate pending applicants take precedence as
// idempotent OK with no write; full guild or full applicant queue returns CodeFull.
func (s State) applyApply(uid, sid int64) (State, bool, byte) {
	if s.hasMember(uid) || s.applicantIndex(uid) >= 0 {
		return s, false, CodeOK
	}
	if len(s.Members) >= MaxMembers || len(s.Applicants) >= MaxApplicants {
		return s, false, CodeFull
	}
	next := s.clone()
	next.Applicants = append(next.Applicants, Participant{UID: uid, SID: sid})
	return next, true, CodeOK
}

// applyApprove returns (nextState, changed, businessCode).
// Non-leader is always rejected first with CodeForbidden.
// Leader re-approving an existing member is idempotent OK with no write.
// Missing applicant returns CodeNotFound; full guild returns CodeFull while
// preserving remaining pending applicants.
func (s State) applyApprove(actorUID, targetUID int64) (State, bool, byte) {
	if actorUID != s.Leader {
		return s, false, CodeForbidden
	}
	if s.hasMember(targetUID) {
		return s, false, CodeOK
	}
	idx := s.applicantIndex(targetUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	if len(s.Members) >= MaxMembers {
		return s, false, CodeFull
	}
	next := s.clone()
	promoted := next.Applicants[idx]
	next.Members = append(next.Members, promoted)
	next.Applicants = slices.Delete(next.Applicants, idx, idx+1)
	if len(next.Applicants) == 0 {
		next.Applicants = nil
	}
	return next, true, CodeOK
}

func toSaveSet(s State) bson.M {
	return bson.M{
		"leader":     s.Leader,
		"members":    s.Members,
		"applicants": s.Applicants,
		"closed":     false,
	}
}

// decodeGuild decodes a guild document returned by Store.Acquire without
// requiring an ownership metadata subdocument in raw (so both *ownership.Store
// and generalized demo memory stores work identically).
func decodeGuild(raw bson.Raw, id int64) (State, error) {
	invalid := fmt.Errorf("invalid guild snapshot for id %d", id)
	if len(raw) == 0 || id <= 0 {
		return State{}, invalid
	}
	docID, ok := bsonInt64(raw.Lookup("_id"))
	if !ok || docID != id {
		return State{}, invalid
	}
	version, ok := bsonInt64(raw.Lookup("version"))
	if !ok || version < 0 {
		return State{}, invalid
	}
	closedVal := raw.Lookup("closed")
	if closedVal.Type == 0 {
		return State{}, invalid
	}
	closed, ok := closedVal.BooleanOK()
	if !ok {
		return State{}, invalid
	}
	if closed {
		return State{ID: id, Version: version, Closed: true}, ownership.ErrClosed
	}

	s := State{ID: id, Version: version, Closed: false}
	if version == 0 {
		for _, field := range []string{"leader", "members", "applicants"} {
			if raw.Lookup(field).Type != 0 {
				return State{}, invalid
			}
		}
		if raw.Lookup("ownership", "commit").Type != 0 || raw.Lookup("ownership", "digest").Type != 0 {
			return State{}, invalid
		}
		return s, nil
	}

	leader, ok := bsonInt64(raw.Lookup("leader"))
	if !ok || leader <= 0 {
		return State{}, invalid
	}
	members, ok := decodeParticipants(raw.Lookup("members"), false)
	if !ok || len(members) == 0 || len(members) > MaxMembers || members[0].UID != leader {
		return State{}, invalid
	}
	applicants, ok := decodeParticipants(raw.Lookup("applicants"), true)
	if !ok || len(applicants) > MaxApplicants {
		return State{}, invalid
	}
	seen := make(map[int64]struct{}, len(members)+len(applicants))
	for _, m := range members {
		if _, dup := seen[m.UID]; dup {
			return State{}, invalid
		}
		seen[m.UID] = struct{}{}
	}
	for _, a := range applicants {
		if _, dup := seen[a.UID]; dup {
			return State{}, invalid
		}
		seen[a.UID] = struct{}{}
	}
	s.Leader = leader
	s.Members = members
	s.Applicants = applicants
	return s, nil
}

func bsonInt64(v bson.RawValue) (int64, bool) {
	if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
		return 0, false
	}
	return v.AsInt64OK()
}

func decodeParticipants(v bson.RawValue, allowNull bool) ([]Participant, bool) {
	if allowNull && v.Type == bson.TypeNull {
		return nil, true
	}
	arr, ok := v.ArrayOK()
	if !ok {
		return nil, false
	}
	vals, err := arr.Values()
	if err != nil {
		return nil, false
	}
	if len(vals) == 0 {
		return nil, true
	}
	out := make([]Participant, len(vals))
	for i, val := range vals {
		doc, ok := val.DocumentOK()
		if !ok {
			return nil, false
		}
		uid, okU := bsonInt64(doc.Lookup("uid"))
		sid, okS := bsonInt64(doc.Lookup("sid"))
		if !okU || !okS || uid <= 0 || sid <= 0 {
			return nil, false
		}
		out[i] = Participant{UID: uid, SID: sid}
	}
	return out, true
}
