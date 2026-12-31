// Package guild implements the co-located guild domain runtime, single-key
// actor serialization, ownership-backed persistence, and compact wire protocol.
package guild

import (
	"encoding/binary"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
)

const (
	ModuleID int32 = int32(climod.ModuleID_Guild)

	SeqCreate  int32 = int32(cliseq.GuildSeq_GuildCreate)
	SeqApply   int32 = int32(cliseq.GuildSeq_GuildApply)
	SeqApprove int32 = int32(cliseq.GuildSeq_GuildApprove)
	SeqDetail  int32 = int32(cliseq.GuildSeq_GuildDetail)

	WireVersion byte = 1

	CodeOK          byte = 0
	CodeForbidden   byte = 1
	CodeConflict    byte = 2
	CodeFull        byte = 3
	CodeNotFound    byte = 4
	CodeUnavailable byte = 5
	CodeInvalid     byte = 6
	CodeClosed      byte = 7

	RoleVisitor   byte = 0
	RoleLeader    byte = 1
	RoleMember    byte = 2
	RoleApplicant byte = 3
	RoleOfficer   byte = 4

	MaxMembers    = 2
	MaxApplicants = 32
)

// IsCreateSeq reports whether seq creates a guild (v1 101 or v2 201).
func IsCreateSeq(seq int32) bool {
	return seq == SeqCreate || seq == SeqV2Create
}

// ValidSeq reports whether seq is a valid v1 or v2 guild command.
func ValidSeq(seq int32) bool {
	switch seq {
	case SeqCreate, SeqApply, SeqApprove, SeqDetail:
		return true
	default:
		return IsV2Seq(seq)
	}
}

// decodeRequest validates the compact single-frame guild request Data.
// Create, Apply, and Detail require exact 1 byte {1}.
// Approve requires exact 9 bytes: version {1} + 8-byte big-endian positive int64 target UID.
func decodeRequest(seq int32, data []byte) (int64, bool) {
	switch seq {
	case SeqCreate, SeqApply, SeqDetail:
		return 0, len(data) == 1 && data[0] == WireVersion
	case SeqApprove:
		if len(data) != 9 || data[0] != WireVersion {
			return 0, false
		}
		target := int64(binary.BigEndian.Uint64(data[1:9]))
		if target <= 0 {
			return 0, false
		}
		return target, true
	default:
		return 0, false
	}
}

// encodeError returns the strictly 2-byte business error reply {1, code}.
func encodeError(code byte) []byte {
	return []byte{WireVersion, code}
}

// encodeOK encodes a committed guild snapshot projected for actorUID:
//   - byte 0: wire version (1)
//   - byte 1: CodeOK (0)
//   - bytes 2..9: big-endian positive int64 snapshot version
//   - byte 10: actor role (0 visitor, 1 leader, 2 member, 3 applicant)
//   - byte 11: visible member count M + M * (8B UID, 8B SID) big-endian pairs (leader first)
//   - next byte: visible applicant count A + A * (8B UID, 8B SID) big-endian pairs
//
// Visitors and applicants see empty member and applicant lists; regular members
// see members only and never pending applicants; only the leader sees both.
func encodeOK(s State, actorUID int64) []byte {
	if len(s.Members) > MaxMembers {
		return encodeError(CodeInvalid)
	}
	role := s.roleOf(actorUID)
	if role == RoleOfficer {
		role = RoleMember
	}
	var visMembers, visApplicants []Participant
	switch role {
	case RoleLeader:
		visMembers = s.Members
		visApplicants = s.Applicants
	case RoleMember:
		visMembers = s.Members
	case RoleVisitor, RoleApplicant:
	}

	out := make([]byte, 13+16*len(visMembers)+16*len(visApplicants))
	out[0] = WireVersion
	out[1] = CodeOK
	binary.BigEndian.PutUint64(out[2:10], uint64(s.Version))
	out[10] = role
	out[11] = byte(len(visMembers))
	off := 12
	for _, m := range visMembers {
		binary.BigEndian.PutUint64(out[off:off+8], uint64(m.UID))
		binary.BigEndian.PutUint64(out[off+8:off+16], uint64(m.SID))
		off += 16
	}
	out[off] = byte(len(visApplicants))
	off++
	for _, a := range visApplicants {
		binary.BigEndian.PutUint64(out[off:off+8], uint64(a.UID))
		binary.BigEndian.PutUint64(out[off+8:off+16], uint64(a.SID))
		off += 16
	}
	return out
}
