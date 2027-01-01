package guild

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	SchemaVersionV1 int32 = 1
	SchemaVersionV2 int32 = 2

	MaxMembersV1        = MaxMembers
	DefaultMaxMembersV2 = 50
	MaxMembersV2Cap     = 200
	MaxMessages         = 100
	MaxMessageBytes     = 512
	DefaultMessageLimit = 50
)

// Participant identifies a guild member or applicant by globally unique UID and
// session-selected positive SID. v2 adds role and lifecycle timestamps.
type Participant struct {
	UID       int64 `bson:"uid"`
	SID       int64 `bson:"sid"`
	Role      byte  `bson:"role,omitempty"`
	JoinedAt  int64 `bson:"joined_at,omitempty"`
	AppliedAt int64 `bson:"applied_at,omitempty"`
	ExpireAt  int64 `bson:"expire_at,omitempty"`
}

// Message is one bounded persisted guild message.
type Message struct {
	ID        int64  `bson:"id"`
	SenderUID int64  `bson:"sender_uid"`
	SenderSID int64  `bson:"sender_sid"`
	Content   string `bson:"content"`
	CreatedAt int64  `bson:"created_at"`
}

// State is the authoritative in-memory snapshot of one guild.
type State struct {
	ID            int64         `bson:"_id"`
	Version       int64         `bson:"version"`
	SchemaVersion int32         `bson:"schema_version,omitempty"`
	Closed        bool          `bson:"closed"`
	Leader        int64         `bson:"leader"`
	Name          string        `bson:"name,omitempty"`
	MaxMembers    int           `bson:"max_members,omitempty"`
	Members       []Participant `bson:"members"`
	Applicants    []Participant `bson:"applicants"`
	Messages      []Message     `bson:"messages,omitempty"`
	NextMessageID int64         `bson:"next_message_id,omitempty"`
}

func (s State) clone() State {
	s.Members = slices.Clone(s.Members)
	s.Applicants = slices.Clone(s.Applicants)
	s.Messages = slices.Clone(s.Messages)
	return s
}

func (s State) effectiveMaxMembers() int {
	if s.SchemaVersion >= SchemaVersionV2 {
		if s.MaxMembers > 0 {
			return s.MaxMembers
		}
		return DefaultMaxMembersV2
	}
	return MaxMembersV1
}

func (s State) memberIndex(uid int64) int {
	return slices.IndexFunc(s.Members, func(p Participant) bool { return p.UID == uid })
}

func (s State) hasMember(uid int64) bool {
	return s.memberIndex(uid) >= 0
}

func (s State) applicantIndex(uid int64) int {
	return slices.IndexFunc(s.Applicants, func(p Participant) bool { return p.UID == uid })
}

func (s State) roleOf(uid int64) byte {
	if idx := s.memberIndex(uid); idx >= 0 {
		if s.Leader == uid {
			return RoleLeader
		}
		if s.Members[idx].Role == RoleOfficer {
			return RoleOfficer
		}
		return RoleMember
	}
	if s.applicantIndex(uid) >= 0 {
		return RoleApplicant
	}
	return RoleVisitor
}

// applyCreate returns (nextState, changed, businessCode) for v1 create.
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
func (s State) applyApply(uid, sid int64) (State, bool, byte) {
	if s.hasMember(uid) || s.applicantIndex(uid) >= 0 {
		return s, false, CodeOK
	}
	if len(s.Members) >= s.effectiveMaxMembers() || len(s.Applicants) >= MaxApplicants {
		return s, false, CodeFull
	}
	next := s.clone()
	next.Applicants = append(next.Applicants, Participant{UID: uid, SID: sid})
	return next, true, CodeOK
}

// applyApprove returns (nextState, changed, businessCode).
// Leader and Officer (in v2) may approve pending applicants.
func (s State) applyApprove(actorUID, targetUID int64) (State, bool, byte) {
	role := s.roleOf(actorUID)
	if role != RoleLeader && role != RoleOfficer {
		return s, false, CodeForbidden
	}
	if s.hasMember(targetUID) {
		return s, false, CodeOK
	}
	idx := s.applicantIndex(targetUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	if len(s.Members) >= s.effectiveMaxMembers() {
		return s, false, CodeFull
	}
	next := s.clone()
	promoted := next.Applicants[idx]
	if next.SchemaVersion >= SchemaVersionV2 {
		promoted.Role = RoleMember
		promoted.AppliedAt = 0
		promoted.ExpireAt = 0
	}
	next.Members = append(next.Members, promoted)
	next.Applicants = slices.Delete(next.Applicants, idx, idx+1)
	if len(next.Applicants) == 0 {
		next.Applicants = nil
	}
	return next, true, CodeOK
}

// applyReject removes a pending applicant (leader or officer only).
func (s State) applyReject(actorUID, targetUID int64) (State, bool, byte) {
	role := s.roleOf(actorUID)
	if role != RoleLeader && role != RoleOfficer {
		return s, false, CodeForbidden
	}
	idx := s.applicantIndex(targetUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	next := s.clone()
	next.Applicants = slices.Delete(next.Applicants, idx, idx+1)
	if len(next.Applicants) == 0 {
		next.Applicants = nil
	}
	return next, true, CodeOK
}

// applyLeave removes a non-leader member voluntarily. The leader must transfer
// leadership or dissolve the guild instead of leaving.
func (s State) applyLeave(actorUID int64) (State, bool, byte) {
	idx := s.memberIndex(actorUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	if s.Leader == actorUID {
		return s, false, CodeConflict
	}
	next := s.clone()
	next.Members = slices.Delete(next.Members, idx, idx+1)
	return next, true, CodeOK
}

// applyKick removes targetUID according to role hierarchy:
//   - Leader can kick any non-self member (member or officer).
//   - Officer can kick regular members only (not leader or officer).
//   - Member/Visitor/Applicant are forbidden.
func (s State) applyKick(actorUID, targetUID int64) (State, bool, byte) {
	actorRole := s.roleOf(actorUID)
	if actorRole != RoleLeader && actorRole != RoleOfficer {
		return s, false, CodeForbidden
	}
	if actorUID == targetUID {
		return s, false, CodeInvalid
	}
	idx := s.memberIndex(targetUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	targetRole := s.roleOf(targetUID)
	if actorRole == RoleOfficer && (targetRole == RoleLeader || targetRole == RoleOfficer) {
		return s, false, CodeForbidden
	}
	next := s.clone()
	next.Members = slices.Delete(next.Members, idx, idx+1)
	return next, true, CodeOK
}

// applySetRole updates a non-leader member's role between RoleOfficer and RoleMember.
// Leader-only; self-targeting or unknown members are rejected.
func (s State) applySetRole(actorUID, targetUID int64, role byte) (State, bool, byte) {
	if s.roleOf(actorUID) != RoleLeader {
		return s, false, CodeForbidden
	}
	if role != RoleOfficer && role != RoleMember {
		return s, false, CodeInvalid
	}
	if actorUID == targetUID {
		return s, false, CodeInvalid
	}
	idx := s.memberIndex(targetUID)
	if idx < 0 {
		return s, false, CodeNotFound
	}
	if s.Members[idx].Role == role {
		return s, false, CodeOK
	}
	next := s.clone()
	next.Members[idx].Role = role
	return next, true, CodeOK
}

// pruneExpiredApplicants drops any pending applicant whose ExpireAt has passed.
// Returns true if at least one applicant was removed.
func (s *State) pruneExpiredApplicants(now int64) bool {
	if now <= 0 || len(s.Applicants) == 0 {
		return false
	}
	kept := slices.DeleteFunc(slices.Clone(s.Applicants), func(a Participant) bool {
		return a.ExpireAt > 0 && now >= a.ExpireAt
	})
	if len(kept) == len(s.Applicants) {
		return false
	}
	if len(kept) == 0 {
		kept = nil
	}
	s.Applicants = kept
	return true
}

// applyPostMessage appends one bounded UTF-8 message for an existing member
// and retains at most the newest MaxMessages entries.
func (s State) applyPostMessage(actorUID, actorSID int64, content string, now int64) (State, Message, bool, byte) {
	role := s.roleOf(actorUID)
	if role != RoleLeader && role != RoleOfficer && role != RoleMember {
		return s, Message{}, false, CodeForbidden
	}
	trimmed := strings.TrimSpace(content)
	if len(trimmed) == 0 || len(trimmed) > MaxMessageBytes || !utf8.ValidString(trimmed) {
		return s, Message{}, false, CodeInvalid
	}
	next := s.clone()
	next.NextMessageID++
	msg := Message{
		ID:        next.NextMessageID,
		SenderUID: actorUID,
		SenderSID: actorSID,
		Content:   trimmed,
		CreatedAt: now,
	}
	next.Messages = append(next.Messages, msg)
	if len(next.Messages) > MaxMessages {
		next.Messages = slices.Clone(next.Messages[len(next.Messages)-MaxMessages:])
	}
	return next, msg, true, CodeOK
}

// applyDissolve permanently closes the guild with a tombstone (leader-only).
// Dissolved guild IDs can never be reused or reopened.
func (s State) applyDissolve(actorUID int64) (State, bool, byte) {
	if s.roleOf(actorUID) != RoleLeader {
		return s, false, CodeForbidden
	}
	next := State{
		ID:            s.ID,
		Version:       s.Version,
		SchemaVersion: SchemaVersionV2,
		Closed:        true,
		Leader:        s.Leader,
		Name:          s.Name,
		MaxMembers:    s.effectiveMaxMembers(),
	}
	return next, true, CodeOK
}

// applyTransferLeader atomically transfers leadership in a single CAS snapshot
// using explicit Leader and Role fields (never relying on members[0]).
func (s State) applyTransferLeader(actorUID, targetUID int64) (State, bool, byte) {
	if s.roleOf(actorUID) != RoleLeader {
		return s, false, CodeForbidden
	}
	if actorUID == targetUID {
		return s, false, CodeInvalid
	}
	oldIdx := s.memberIndex(actorUID)
	newIdx := s.memberIndex(targetUID)
	if oldIdx < 0 || newIdx < 0 {
		return s, false, CodeNotFound
	}
	next := s.clone()
	next.Leader = targetUID
	next.Members[oldIdx].Role = RoleMember
	next.Members[newIdx].Role = RoleLeader
	return next, true, CodeOK
}

// WriteV1Enabled reports whether stage-1 rolling-upgrade mode is enabled
// (read v2 lazily, write v1-compatible BSON, reject v2 mutations).
func WriteV1Enabled() (bool, error) {
	raw, ok := os.LookupEnv(EnvWriteV1)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, errors.New("invalid PANTHEON_GUILD_WRITE_V1")
}

func toSaveSet(s State) bson.M {
	return toSaveSetForMode(s, false)
}

func (s State) upgradeToV2() State {
	if s.SchemaVersion >= SchemaVersionV2 {
		return s
	}
	next := s.clone()
	next.SchemaVersion = SchemaVersionV2
	if next.MaxMembers <= 0 {
		next.MaxMembers = DefaultMaxMembersV2
	}
	for i := range next.Members {
		switch {
		case next.Members[i].UID == next.Leader:
			next.Members[i].Role = RoleLeader
		case next.Members[i].Role == 0:
			next.Members[i].Role = RoleMember
		}
	}
	return next
}

func toSaveSetForMode(s State, writeV1 bool) bson.M {
	if writeV1 {
		members := make(bson.A, 0, len(s.Members))
		for _, m := range s.Members {
			members = append(members, bson.M{"uid": m.UID, "sid": m.SID})
		}
		applicants := make(bson.A, 0, len(s.Applicants))
		for _, a := range s.Applicants {
			applicants = append(applicants, bson.M{"uid": a.UID, "sid": a.SID})
		}
		return bson.M{
			"leader":     s.Leader,
			"members":    members,
			"applicants": applicants,
			"closed":     false,
		}
	}
	if s.SchemaVersion < SchemaVersionV2 {
		return bson.M{
			"leader":     s.Leader,
			"members":    s.Members,
			"applicants": s.Applicants,
			"closed":     false,
		}
	}
	maxMembers := s.MaxMembers
	if maxMembers <= 0 {
		maxMembers = DefaultMaxMembersV2
	}
	set := bson.M{
		"schema_version":  SchemaVersionV2,
		"name":            s.Name,
		"max_members":     maxMembers,
		"leader":          s.Leader,
		"members":         s.Members,
		"applicants":      s.Applicants,
		"messages":        s.Messages,
		"next_message_id": s.NextMessageID,
		"closed":          s.Closed,
	}
	return set
}

// decodeGuild decodes both v1 (missing schema_version or == 1) and v2
// (schema_version == 2) guild snapshots lazily without requiring an ownership
// metadata subdocument in raw.
func decodeGuild(raw bson.Raw, id int64) (State, error) { //nolint:gocognit,gocyclo // strict BSON v1/v2 dual-read decoder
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

	schemaVer := SchemaVersionV1
	if sv := raw.Lookup("schema_version"); sv.Type != 0 {
		n, okSV := bsonInt64(sv)
		if !okSV || (n != int64(SchemaVersionV1) && n != int64(SchemaVersionV2)) {
			return State{}, invalid
		}
		schemaVer = int32(n)
	}
	s.SchemaVersion = schemaVer

	leader, ok := bsonInt64(raw.Lookup("leader"))
	if !ok || leader <= 0 {
		return State{}, invalid
	}

	if schemaVer == SchemaVersionV2 {
		if nv := raw.Lookup("name"); nv.Type != 0 {
			name, okN := nv.StringValueOK()
			if !okN {
				return State{}, invalid
			}
			s.Name = name
		}
		maxMembers := DefaultMaxMembersV2
		if mv := raw.Lookup("max_members"); mv.Type != 0 {
			n, okM := bsonInt64(mv)
			if !okM || n <= 0 || n > MaxMembersV2Cap {
				return State{}, invalid
			}
			maxMembers = int(n)
		}
		s.MaxMembers = maxMembers
	} else {
		s.MaxMembers = MaxMembersV1
	}

	members, ok := decodeParticipants(raw.Lookup("members"), false, schemaVer == SchemaVersionV2)
	if !ok || len(members) == 0 || len(members) > s.MaxMembers {
		return State{}, invalid
	}
	if schemaVer == SchemaVersionV1 {
		if members[0].UID != leader {
			return State{}, invalid
		}
		for i := range members {
			if members[i].UID == leader {
				members[i].Role = RoleLeader
			} else {
				members[i].Role = RoleMember
			}
		}
	} else {
		leaderCount := 0
		leaderMatches := false
		for _, m := range members {
			if m.Role == RoleLeader {
				leaderCount++
				if m.UID == leader {
					leaderMatches = true
				}
			} else if m.Role != RoleMember && m.Role != RoleOfficer {
				return State{}, invalid
			}
		}
		if leaderCount != 1 || !leaderMatches {
			return State{}, invalid
		}
	}

	applicants, ok := decodeParticipants(raw.Lookup("applicants"), true, schemaVer == SchemaVersionV2)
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
	if schemaVer == SchemaVersionV2 {
		if mv := raw.Lookup("messages"); mv.Type != 0 && mv.Type != bson.TypeNull {
			var msgs []Message
			if err := bson.UnmarshalValue(mv.Type, mv.Value, &msgs); err != nil || len(msgs) > MaxMessages {
				return State{}, invalid
			}
			s.Messages = msgs
		}
		if nmv := raw.Lookup("next_message_id"); nmv.Type != 0 {
			n, okNM := bsonInt64(nmv)
			if !okNM || n < 0 {
				return State{}, invalid
			}
			s.NextMessageID = n
		}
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

func decodeParticipants(v bson.RawValue, allowNull, readV2 bool) ([]Participant, bool) { //nolint:gocognit // strict participant array decoder for v1/v2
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
		p := Participant{UID: uid, SID: sid}
		if readV2 {
			if rv := doc.Lookup("role"); rv.Type != 0 {
				n, okR := bsonInt64(rv)
				if !okR || n < 0 || n > int64(RoleOfficer) {
					return nil, false
				}
				p.Role = byte(n)
			}
			if jv := doc.Lookup("joined_at"); jv.Type != 0 {
				n, okJ := bsonInt64(jv)
				if !okJ || n < 0 {
					return nil, false
				}
				p.JoinedAt = n
			}
			if av := doc.Lookup("applied_at"); av.Type != 0 {
				n, okA := bsonInt64(av)
				if !okA || n < 0 {
					return nil, false
				}
				p.AppliedAt = n
			}
			if ev := doc.Lookup("expire_at"); ev.Type != 0 {
				n, okE := bsonInt64(ev)
				if !okE || n < 0 {
					return nil, false
				}
				p.ExpireAt = n
			}
		}
		out[i] = p
	}
	return out, true
}
