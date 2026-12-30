// Package clientwire defines shared wire framing and payload validation for
// announcement (mod=7) and guild (mod=8) client packets.
package clientwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"unicode"
	"unicode/utf8"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
)

const (
	AnnouncementMod      int32 = int32(climod.ModuleID_Announcement)
	AnnouncementSeq      int32 = int32(cliseq.AnnouncementSeq_PublicNotice)
	MaxAnnouncementBytes       = 1024

	GuildMod        int32 = int32(climod.ModuleID_Guild)
	GuildSeqCreate  int32 = int32(cliseq.GuildSeq_GuildCreate)
	GuildSeqApply   int32 = int32(cliseq.GuildSeq_GuildApply)
	GuildSeqApprove int32 = int32(cliseq.GuildSeq_GuildApprove)
	GuildSeqDetail  int32 = int32(cliseq.GuildSeq_GuildDetail)

	GuildWireVersion byte = 1

	GuildCodeOK          byte = 0
	GuildCodeForbidden   byte = 1
	GuildCodeConflict    byte = 2
	GuildCodeFull        byte = 3
	GuildCodeNotFound    byte = 4
	GuildCodeUnavailable byte = 5
	GuildCodeInvalid     byte = 6

	GuildRoleVisitor   byte = 0
	GuildRoleLeader    byte = 1
	GuildRoleMember    byte = 2
	GuildRoleApplicant byte = 3

	GuildMaxMembers    = 2
	GuildMaxApplicants = 32
)

// GuildParticipant identifies one guild member or applicant.
type GuildParticipant struct {
	UID int64
	SID int64
}

// GuildReply is the decoded compact binary reply for a guild command.
type GuildReply struct {
	Code       byte
	Version    int64
	Role       byte
	Members    []GuildParticipant
	Applicants []GuildParticipant
}

// ValidGuildSeq reports whether seq is one of the four frozen guild operations.
func ValidGuildSeq(seq int32) bool {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqApprove, GuildSeqDetail:
		return true
	default:
		return false
	}
}

// ValidateAnnouncementData verifies the frozen UTF-8 public notice payload.
func ValidateAnnouncementData(data []byte) (string, error) {
	if len(data) == 0 || len(data) > MaxAnnouncementBytes {
		return "", errors.New("announcement data length out of range")
	}
	if !utf8.Valid(data) {
		return "", errors.New("announcement data must be valid utf-8")
	}
	text := string(data)
	for _, r := range text {
		if unicode.IsControl(r) {
			return "", errors.New("announcement data must not contain control characters")
		}
	}
	return text, nil
}

// ValidateAnnouncementPacket strictly validates a mod=7 public notice Packet
// before any generic decompression or protobuf unmarshal.
func ValidateAnnouncementPacket(p *clipkt.Packet) (string, error) {
	if p == nil {
		return "", errors.New("announcement packet is nil")
	}
	if p.Mod != AnnouncementMod || p.Seq != AnnouncementSeq {
		return "", fmt.Errorf("invalid announcement mod/seq: %d/%d", p.Mod, p.Seq)
	}
	if p.Compress {
		return "", errors.New("announcement packet must not be compressed")
	}
	if p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
		return "", errors.New("announcement packet must not be fragmented")
	}
	if p.Ver != 0 || p.DataVersion != 0 || p.Obj != 0 || p.RouteId != 0 || p.Index != 0 || p.ConnId != 0 {
		return "", errors.New("announcement packet has forbidden non-zero header field")
	}
	return ValidateAnnouncementData(p.Data)
}

// ValidateGuildPacketHeader rejects forbidden framing headers on mod=8 packets
// before any generic decompression or protobuf unmarshal.
func ValidateGuildPacketHeader(p *clipkt.Packet) error {
	if p == nil {
		return errors.New("guild packet is nil")
	}
	if p.Mod != GuildMod || !ValidGuildSeq(p.Seq) {
		return fmt.Errorf("invalid guild mod/seq: %d/%d", p.Mod, p.Seq)
	}
	if p.Compress {
		return errors.New("guild packet must not be compressed")
	}
	if p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
		return errors.New("guild packet must not be fragmented")
	}
	if p.Ver != 0 {
		return errors.New("guild packet ver must be zero")
	}
	if p.DataVersion != 0 {
		return errors.New("guild packet data_version must be zero")
	}
	return nil
}

// EncodeGuildRequest builds the exact binary Data for a mod=8 request.
// Create, Apply, and Detail require targetUID == 0; Approve requires targetUID > 0.
func EncodeGuildRequest(seq int32, targetUID int64) ([]byte, error) {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqDetail:
		if targetUID != 0 {
			return nil, fmt.Errorf("guild seq=%d forbids target uid", seq)
		}
		return []byte{GuildWireVersion}, nil
	case GuildSeqApprove:
		if targetUID <= 0 {
			return nil, fmt.Errorf("guild approve requires positive target uid, got %d", targetUID)
		}
		buf := make([]byte, 9)
		buf[0] = GuildWireVersion
		binary.BigEndian.PutUint64(buf[1:9], uint64(targetUID))
		return buf, nil
	default:
		return nil, fmt.Errorf("invalid guild seq=%d", seq)
	}
}

// DecodeGuildRequest validates the compact binary request Data for a guild command.
func DecodeGuildRequest(seq int32, data []byte) (int64, bool) {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqDetail:
		return 0, len(data) == 1 && data[0] == GuildWireVersion
	case GuildSeqApprove:
		if len(data) != 9 || data[0] != GuildWireVersion {
			return 0, false
		}
		raw := binary.BigEndian.Uint64(data[1:9])
		target := int64(raw)
		if raw == 0 || target <= 0 {
			return 0, false
		}
		return target, true
	default:
		return 0, false
	}
}

// EncodeGuildErrorReply returns the strictly 2-byte business error reply {1, code}.
func EncodeGuildErrorReply(code byte) []byte {
	return []byte{GuildWireVersion, code}
}

// DecodeGuildReply parses and strictly validates a compact binary guild reply.
func DecodeGuildReply(data []byte) (GuildReply, error) {
	if len(data) < 2 {
		return GuildReply{}, errors.New("guild reply too short")
	}
	if data[0] != GuildWireVersion {
		return GuildReply{}, fmt.Errorf("unsupported guild reply version=%d", data[0])
	}
	code := data[1]
	if code > GuildCodeInvalid {
		return GuildReply{}, fmt.Errorf("invalid guild reply code=%d", code)
	}
	if code != GuildCodeOK {
		if len(data) != 2 {
			return GuildReply{}, fmt.Errorf("non-ok guild reply must be 2 bytes, got %d", len(data))
		}
		return GuildReply{Code: code}, nil
	}
	if len(data) < 13 {
		return GuildReply{}, fmt.Errorf("ok guild reply too short: %d", len(data))
	}
	rawVer := binary.BigEndian.Uint64(data[2:10])
	ver := int64(rawVer)
	if rawVer == 0 || ver <= 0 {
		return GuildReply{}, errors.New("guild reply version must be positive")
	}
	role := data[10]
	if role > GuildRoleApplicant {
		return GuildReply{}, fmt.Errorf("invalid guild reply role=%d", role)
	}
	memberCount := int(data[11])
	if err := validateRoleCounts(role, memberCount, 0, false); err != nil {
		return GuildReply{}, err
	}
	reader := bytes.NewReader(data[12:])
	members, err := readParticipants(reader, memberCount)
	if err != nil {
		return GuildReply{}, fmt.Errorf("guild reply members: %w", err)
	}
	appCountByte, err := reader.ReadByte()
	if err != nil {
		return GuildReply{}, errors.New("guild reply truncated before applicants")
	}
	applicantCount := int(appCountByte)
	if err := validateRoleCounts(role, memberCount, applicantCount, true); err != nil {
		return GuildReply{}, err
	}
	applicants, err := readParticipants(reader, applicantCount)
	if err != nil {
		return GuildReply{}, fmt.Errorf("guild reply applicants: %w", err)
	}
	if reader.Len() != 0 {
		return GuildReply{}, fmt.Errorf("guild reply has %d trailing bytes", reader.Len())
	}
	for _, m := range members {
		for _, a := range applicants {
			if m.UID == a.UID {
				return GuildReply{}, fmt.Errorf("guild reply uid=%d present in both members and applicants", m.UID)
			}
		}
	}
	return GuildReply{
		Code:       code,
		Version:    ver,
		Role:       role,
		Members:    members,
		Applicants: applicants,
	}, nil
}

// ValidateGuildReplyForOperation checks actor- and operation-specific business
// invariants for a decoded guild reply while preserving valid idempotent calls.
func ValidateGuildReplyForOperation(actorUID int64, seq int32, targetUID int64, reply GuildReply) error {
	if actorUID <= 0 {
		return fmt.Errorf("positive actor uid required, got %d", actorUID)
	}
	if !ValidGuildSeq(seq) {
		return fmt.Errorf("invalid guild seq=%d", seq)
	}
	if reply.Code != GuildCodeOK {
		return nil
	}
	if err := validateGuildRoleMembership(actorUID, reply); err != nil {
		return err
	}
	switch seq {
	case GuildSeqCreate:
		if reply.Role != GuildRoleLeader {
			return fmt.Errorf("guild create ok reply must report leader role, got %d", reply.Role)
		}
	case GuildSeqApply:
		if reply.Role == GuildRoleVisitor {
			return errors.New("guild apply ok reply cannot report visitor role")
		}
	case GuildSeqApprove:
		if reply.Role != GuildRoleLeader {
			return fmt.Errorf("guild approve ok reply must report leader role, got %d", reply.Role)
		}
		if targetUID <= 0 {
			return fmt.Errorf("guild approve requires positive target uid, got %d", targetUID)
		}
		if !hasParticipant(reply.Members, targetUID) {
			return fmt.Errorf("guild approve ok reply missing approved target uid=%d in members", targetUID)
		}
	case GuildSeqDetail:
	}
	return nil
}

func validateGuildRoleMembership(actorUID int64, reply GuildReply) error {
	switch reply.Role {
	case GuildRoleLeader:
		if len(reply.Members) == 0 || reply.Members[0].UID != actorUID {
			return fmt.Errorf("guild leader reply must list actor uid=%d as members[0]", actorUID)
		}
	case GuildRoleMember:
		if len(reply.Members) < 2 {
			return fmt.Errorf("guild member reply requires leader plus member, got %d members", len(reply.Members))
		}
		if reply.Members[0].UID == actorUID {
			return fmt.Errorf("guild regular member uid=%d cannot occupy leader slot members[0]", actorUID)
		}
		if !hasParticipant(reply.Members[1:], actorUID) {
			return fmt.Errorf("guild member reply missing actor uid=%d in members", actorUID)
		}
	case GuildRoleVisitor, GuildRoleApplicant:
		if len(reply.Members) != 0 || len(reply.Applicants) != 0 {
			return fmt.Errorf("guild role=%d must have empty members and applicants", reply.Role)
		}
	default:
		return fmt.Errorf("invalid guild reply role=%d", reply.Role)
	}
	return nil
}

func hasParticipant(list []GuildParticipant, uid int64) bool {
	for _, p := range list {
		if p.UID == uid {
			return true
		}
	}
	return false
}

func validateRoleCounts(role byte, memberCount, applicantCount int, checkApplicants bool) error {
	if memberCount > GuildMaxMembers {
		return fmt.Errorf("guild reply member count=%d exceeds max", memberCount)
	}
	switch role {
	case GuildRoleVisitor, GuildRoleApplicant:
		if memberCount != 0 {
			return fmt.Errorf("guild role=%d must have empty members, got %d", role, memberCount)
		}
	case GuildRoleLeader, GuildRoleMember:
		if memberCount == 0 {
			return fmt.Errorf("guild role=%d requires at least one member", role)
		}
	}
	if !checkApplicants {
		return nil
	}
	if applicantCount > GuildMaxApplicants {
		return fmt.Errorf("guild reply applicant count=%d exceeds max", applicantCount)
	}
	if role != GuildRoleLeader && applicantCount != 0 {
		return fmt.Errorf("guild role=%d must have empty applicants, got %d", role, applicantCount)
	}
	return nil
}

func readParticipants(r *bytes.Reader, count int) ([]GuildParticipant, error) {
	if count == 0 {
		return nil, nil
	}
	out := make([]GuildParticipant, count)
	seen := make(map[int64]struct{}, count)
	var entry [16]byte
	for i := range count {
		if _, err := io.ReadFull(r, entry[:]); err != nil {
			return nil, fmt.Errorf("participant[%d] truncated: %w", i, err)
		}
		uidRaw := binary.BigEndian.Uint64(entry[:8])
		sidRaw := binary.BigEndian.Uint64(entry[8:])
		uid, sid := int64(uidRaw), int64(sidRaw)
		if uidRaw == 0 || uid <= 0 || sidRaw == 0 || sid <= 0 {
			return nil, fmt.Errorf("participant[%d] has non-positive identity", i)
		}
		if _, dup := seen[uid]; dup {
			return nil, fmt.Errorf("duplicate participant uid=%d", uid)
		}
		seen[uid] = struct{}{}
		out[i] = GuildParticipant{UID: uid, SID: sid}
	}
	return out, nil
}
