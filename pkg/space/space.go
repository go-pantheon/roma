// Package space manages participation independently of connections and simulation ticks.
package space

import (
	"context"
	"errors"
	"slices"
)

type Member struct{ UID, JoinedAt int64 }
type State struct {
	ID                              int64 `bson:"_id"`
	Kind, Owner, CreatedAt, Version int64
	Members                         []Member
	Requests, Invitees              []int64
	Closed                          bool
}

type Action uint8

const (
	Create Action = iota + 1
	Request
	Invite
	Accept
	Approve
	Kick
	Leave
	Close
)

type Command struct {
	ID, Actor, Target, Kind int64
	Action                  Action
}

var (
	ErrInvalid   = errors.New("invalid command")
	ErrMissing   = errors.New("space missing")
	ErrConflict  = errors.New("version conflict")
	ErrClosed    = errors.New("space closed")
	ErrExists    = errors.New("space exists")
	ErrForbidden = errors.New("owner required")
	ErrOwner     = errors.New("owner cannot leave")
	ErrNoRequest = errors.New("request missing")
	ErrNoInvite  = errors.New("invitation missing")
	ErrMember    = errors.New("already a member")
	ErrAbsent    = errors.New("member missing")
	ErrFull      = errors.New("participation record limit")
)

// Store returns detached snapshots. Commit must insert for version zero or
// replace exactly the matching version. Only definite conflicts may be retried.
type Store interface {
	Load(context.Context, int64) (State, error)
	Commit(context.Context, int64, State) error
}

func Execute(ctx context.Context, store Store, c Command, now int64) (State, error) {
	if c.Actor <= 0 || c.ID <= 0 {
		return State{}, ErrInvalid
	}
	for range 8 {
		if err := ctx.Err(); err != nil {
			return State{}, err
		}
		s, err := store.Load(ctx, c.ID)
		if errors.Is(err, ErrMissing) && c.Action == Create {
			s = State{ID: c.ID}
		} else if err != nil {
			return State{}, err
		}
		if s.ID != c.ID {
			return State{}, ErrInvalid
		}
		prior := s.Version
		changed, err := s.apply(c, now)
		if err != nil {
			return State{}, err
		}
		if !changed {
			return s, nil
		}
		s.Version = prior + 1
		err = store.Commit(ctx, prior, s)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return State{}, err
		}
		return s, nil
	}
	return State{}, ErrConflict
}

func (s State) Has(uid int64) bool {
	return slices.ContainsFunc(s.Members, func(m Member) bool { return m.UID == uid })
}

func (s *State) apply(c Command, now int64) (bool, error) {
	if s.Closed {
		if c.Action == Close && s.Owner == c.Actor {
			return false, nil
		}
		return false, ErrClosed
	}
	if c.Action == Create {
		if c.Kind <= 0 {
			return false, ErrInvalid
		}
		if s.Version != 0 {
			if s.Owner == c.Actor && s.Kind == c.Kind {
				return false, nil
			}
			return false, ErrExists
		}
		*s = New(c.ID, c.Actor, c.Kind, now)
		return true, nil
	}
	uid := c.Actor
	switch c.Action {
	case Invite, Approve, Kick:
		if c.Actor != s.Owner {
			return false, ErrForbidden
		}
		if c.Target <= 0 {
			return false, ErrInvalid
		}
		uid = c.Target
	case Close:
		if c.Actor != s.Owner {
			return false, ErrForbidden
		}
		s.Closed = true
		s.Members, s.Invitees, s.Requests = nil, nil, nil
		return true, nil
	case Leave, Accept, Request:
	default:
		return false, ErrInvalid
	}
	return s.changeMember(c.Action, uid, now)
}

func (s *State) changeMember(action Action, uid, now int64) (bool, error) {
	// Bound storage and wire costs. Game-specific admission limits belong to the caller.
	const limit = 4096
	member := s.Has(uid)
	switch action {
	case Invite, Request:
		if member {
			return false, ErrMember
		}
		list := &s.Requests
		if action == Invite {
			list = &s.Invitees
		}
		if slices.Contains(*list, uid) {
			return false, nil
		}
		if len(*list) >= limit {
			return false, ErrFull
		}
		*list = append(slices.Clone(*list), uid)
	case Accept, Approve:
		if member {
			return false, nil
		}
		if action == Accept && !slices.Contains(s.Invitees, uid) {
			return false, ErrNoInvite
		}
		if action == Approve && !slices.Contains(s.Requests, uid) {
			return false, ErrNoRequest
		}
		if len(s.Members) >= limit {
			return false, ErrFull
		}
		s.Members = append(slices.Clone(s.Members), Member{uid, now})
		remove := func(v int64) bool { return v == uid }
		s.Requests = slices.DeleteFunc(slices.Clone(s.Requests), remove)
		s.Invitees = slices.DeleteFunc(slices.Clone(s.Invitees), remove)
	case Kick, Leave:
		if uid == s.Owner {
			return false, ErrOwner
		}
		if !member {
			return false, ErrAbsent
		}
		s.Members = slices.DeleteFunc(slices.Clone(s.Members), func(m Member) bool { return m.UID == uid })
	}
	return true, nil
}

// New constructs the first persisted revision after command validation.
func New(id, owner, kind, now int64) State {
	return State{ID: id, Owner: owner, Kind: kind, CreatedAt: now, Version: 1, Members: []Member{{UID: owner, JoinedAt: now}}}
}
