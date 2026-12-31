package guild

import (
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

const (
	SeqV2Create         int32 = int32(cliseq.GuildSeq_GuildV2Create)
	SeqV2Apply          int32 = int32(cliseq.GuildSeq_GuildV2Apply)
	SeqV2Approve        int32 = int32(cliseq.GuildSeq_GuildV2Approve)
	SeqV2Detail         int32 = int32(cliseq.GuildSeq_GuildV2Detail)
	SeqV2Reject         int32 = int32(cliseq.GuildSeq_GuildV2Reject)
	SeqV2Leave          int32 = int32(cliseq.GuildSeq_GuildV2Leave)
	SeqV2Kick           int32 = int32(cliseq.GuildSeq_GuildV2Kick)
	SeqV2SetRole        int32 = int32(cliseq.GuildSeq_GuildV2SetRole)
	SeqV2TransferLeader int32 = int32(cliseq.GuildSeq_GuildV2TransferLeader)
	SeqV2Search         int32 = int32(cliseq.GuildSeq_GuildV2Search)
	SeqV2PostMessage    int32 = int32(cliseq.GuildSeq_GuildV2PostMessage)
	SeqV2ListMessages   int32 = int32(cliseq.GuildSeq_GuildV2ListMessages)
	SeqV2Dissolve       int32 = int32(cliseq.GuildSeq_GuildV2Dissolve)
)

const defaultApplicantTTL = 7 * 24 * time.Hour

// IsV2Seq reports whether seq belongs to the Protobuf v2 guild contract (201..213).
func IsV2Seq(seq int32) bool {
	switch seq {
	case SeqV2Create, SeqV2Apply, SeqV2Approve, SeqV2Detail,
		SeqV2Reject, SeqV2Leave, SeqV2Kick,
		SeqV2SetRole, SeqV2TransferLeader,
		SeqV2Search, SeqV2PostMessage, SeqV2ListMessages,
		SeqV2Dissolve:
		return true
	default:
		return false
	}
}

func encodeV2Error(code byte) []byte {
	raw, _ := proto.Marshal(&climsg.SCGuildReply{Code: climsg.GuildCode(code)})
	return raw
}

func encodeV2Reply(s State, actorUID int64, now int64) []byte {
	role := s.roleOf(actorUID)
	reply := &climsg.SCGuildReply{
		Code:       climsg.GuildCode_GUILD_CODE_OK,
		Version:    s.Version,
		Role:       climsg.GuildRole(role),
		LeaderUid:  s.Leader,
		MaxMembers: uint32(s.effectiveMaxMembers()),
		Name:       s.Name,
		Closed:     s.Closed,
	}
	if role == RoleLeader || role == RoleOfficer || role == RoleMember {
		reply.Members = make([]*climsg.GuildMember, len(s.Members))
		for i, m := range s.Members {
			r := m.Role
			if m.UID == s.Leader {
				r = RoleLeader
			} else if r == 0 {
				r = RoleMember
			}
			reply.Members[i] = &climsg.GuildMember{
				Uid:      m.UID,
				Sid:      m.SID,
				Role:     climsg.GuildRole(r),
				JoinedAt: m.JoinedAt,
			}
		}
	}
	if role == RoleLeader || role == RoleOfficer {
		for _, a := range s.Applicants {
			if now > 0 && a.ExpireAt > 0 && now >= a.ExpireAt {
				continue
			}
			reply.Applicants = append(reply.Applicants, &climsg.GuildApplicant{
				Uid:       a.UID,
				Sid:       a.SID,
				AppliedAt: a.AppliedAt,
				ExpireAt:  a.ExpireAt,
			})
		}
	}
	raw, _ := proto.Marshal(reply)
	return raw
}

func encodeV2MessagesReply(s State, actorUID, afterID int64, limit uint32) []byte {
	role := s.roleOf(actorUID)
	if role != RoleLeader && role != RoleOfficer && role != RoleMember {
		raw, _ := proto.Marshal(&climsg.SCGuildMessagesReply{Code: climsg.GuildCode_GUILD_CODE_FORBIDDEN})
		return raw
	}
	lim := int(limit)
	if lim <= 0 {
		lim = DefaultMessageLimit
	}
	if lim > MaxMessages {
		lim = MaxMessages
	}
	reply := &climsg.SCGuildMessagesReply{
		Code:    climsg.GuildCode_GUILD_CODE_OK,
		Version: s.Version,
	}
	for _, m := range s.Messages {
		if m.ID <= afterID {
			continue
		}
		reply.Messages = append(reply.Messages, &climsg.GuildMessage{
			Id:        m.ID,
			SenderUid: m.SenderUID,
			SenderSid: m.SenderSID,
			Content:   m.Content,
			CreatedAt: m.CreatedAt,
		})
		if len(reply.Messages) >= lim {
			break
		}
	}
	raw, _ := proto.Marshal(reply)
	return raw
}

func (s State) applyCreateV2(uid, sid int64, name string, maxMembers uint32, now int64) (State, bool, byte) {
	if s.Version == 0 {
		capVal := DefaultMaxMembersV2
		if maxMembers > 0 {
			if maxMembers > MaxMembersV2Cap {
				return s, false, CodeInvalid
			}
			capVal = int(maxMembers)
		}
		next := State{
			ID:            s.ID,
			Version:       0,
			SchemaVersion: SchemaVersionV2,
			Closed:        false,
			Leader:        uid,
			Name:          name,
			MaxMembers:    capVal,
			Members: []Participant{{
				UID:      uid,
				SID:      sid,
				Role:     RoleLeader,
				JoinedAt: now,
			}},
		}
		return next, true, CodeOK
	}
	if s.Leader == uid {
		return s, false, CodeOK
	}
	return s, false, CodeConflict
}

func (s State) applyApplyV2(uid, sid, now int64, ttl time.Duration) (State, bool, byte) {
	if ttl <= 0 {
		ttl = defaultApplicantTTL
	}
	base := s.clone()
	pruned := base.pruneExpiredApplicants(now)
	if base.hasMember(uid) || base.applicantIndex(uid) >= 0 {
		return base, pruned, CodeOK
	}
	if len(base.Members) >= base.effectiveMaxMembers() || len(base.Applicants) >= MaxApplicants {
		return s, false, CodeFull
	}
	if base.SchemaVersion < SchemaVersionV2 {
		base.SchemaVersion = SchemaVersionV2
		if base.MaxMembers <= 0 {
			base.MaxMembers = DefaultMaxMembersV2
		}
		for i := range base.Members {
			if base.Members[i].UID == base.Leader {
				base.Members[i].Role = RoleLeader
			} else if base.Members[i].Role == 0 {
				base.Members[i].Role = RoleMember
			}
		}
	}
	base.Applicants = append(base.Applicants, Participant{
		UID:       uid,
		SID:       sid,
		AppliedAt: now,
		ExpireAt:  now + max(int64(ttl/time.Second), 1),
	})
	return base, true, CodeOK
}

func (b *Binding) applyCommandV2(s State, seq int32, data []byte, now int64) (State, bool, byte) { //nolint:gocognit,gocyclo // flat Mod 8 v2 command dispatch table
	ttl := b.rt.getApplicantTTL()
	switch seq {
	case SeqV2Create:
		var req climsg.CSGuildCreate
		if err := proto.Unmarshal(data, &req); err != nil {
			return State{}, false, CodeInvalid
		}
		return s.applyCreateV2(b.uid, b.sid, req.Name, req.MaxMembers, now)
	case SeqV2Apply:
		var req climsg.CSGuildApply
		if err := proto.Unmarshal(data, &req); err != nil {
			return State{}, false, CodeInvalid
		}
		return s.applyApplyV2(b.uid, b.sid, now, ttl)
	case SeqV2Approve:
		var req climsg.CSGuildApprove
		if err := proto.Unmarshal(data, &req); err != nil || req.TargetUid <= 0 {
			return State{}, false, CodeInvalid
		}
		base := s.clone()
		pruned := base.pruneExpiredApplicants(now)
		next, changed, code := base.applyApprove(b.uid, req.TargetUid)
		if changed && next.SchemaVersion >= SchemaVersionV2 {
			if idx := next.memberIndex(req.TargetUid); idx >= 0 && next.Members[idx].JoinedAt == 0 {
				next.Members[idx].JoinedAt = now
			}
		}
		if code != CodeOK {
			return next, false, code
		}
		return next, changed || pruned, code
	case SeqV2Detail:
		var req climsg.CSGuildDetail
		if err := proto.Unmarshal(data, &req); err != nil {
			return State{}, false, CodeInvalid
		}
		return State{}, false, CodeOK
	case SeqV2Reject:
		var req climsg.CSGuildReject
		if err := proto.Unmarshal(data, &req); err != nil || req.TargetUid <= 0 {
			return State{}, false, CodeInvalid
		}
		base := s.clone()
		pruned := base.pruneExpiredApplicants(now)
		next, changed, code := base.applyReject(b.uid, req.TargetUid)
		if code != CodeOK {
			return next, false, code
		}
		return next, changed || pruned, code
	case SeqV2Leave:
		var req climsg.CSGuildLeave
		if err := proto.Unmarshal(data, &req); err != nil {
			return State{}, false, CodeInvalid
		}
		return s.applyLeave(b.uid)
	case SeqV2Kick:
		var req climsg.CSGuildKick
		if err := proto.Unmarshal(data, &req); err != nil || req.TargetUid <= 0 {
			return State{}, false, CodeInvalid
		}
		return s.applyKick(b.uid, req.TargetUid)
	case SeqV2SetRole:
		var req climsg.CSGuildSetRole
		if err := proto.Unmarshal(data, &req); err != nil || req.TargetUid <= 0 {
			return State{}, false, CodeInvalid
		}
		return s.applySetRole(b.uid, req.TargetUid, byte(req.Role))
	case SeqV2TransferLeader:
		var req climsg.CSGuildTransferLeader
		if err := proto.Unmarshal(data, &req); err != nil || req.TargetUid <= 0 {
			return State{}, false, CodeInvalid
		}
		return s.applyTransferLeader(b.uid, req.TargetUid)
	case SeqV2Dissolve:
		var req climsg.CSGuildDissolve
		if err := proto.Unmarshal(data, &req); err != nil {
			return State{}, false, CodeInvalid
		}
		return s.applyDissolve(b.uid)
	default:
		return State{}, false, CodeInvalid
	}
}
