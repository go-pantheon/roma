// Package settlement records the agreed result of a single PvP match.
package settlement

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalid  = errors.New("invalid match agreement")
	ErrConflict = errors.New("match already settled with different terms or result")
	ErrNotFound = errors.New("match settlement not found")
)

// Agreement is supplied by the trusted match authority after both players agree.
// Player positions are significant. A zero Winner denotes a draw.
type Agreement struct {
	MatchID int64
	PlayerA int64
	PlayerB int64
	Winner  int64
	Points  int64
}

type Result struct {
	Agreement
	DeltaA int64
	DeltaB int64
}

func (a Agreement) result() (Result, error) {
	if a.MatchID <= 0 || a.PlayerA <= 0 || a.PlayerB <= 0 || a.PlayerA == a.PlayerB || a.Points <= 0 {
		return Result{}, ErrInvalid
	}
	r := Result{Agreement: a}
	switch a.Winner {
	case a.PlayerA:
		r.DeltaA = a.Points
	case a.PlayerB:
		r.DeltaA = -a.Points
	case 0:
	default:
		return Result{}, ErrInvalid
	}
	r.DeltaB = -r.DeltaA
	return r, nil
}

type Repository interface {
	// InsertIfAbsent must never overwrite a previously committed match.
	InsertIfAbsent(context.Context, Result) error
	Get(context.Context, int64) (Result, error)
}

type Service struct{ repo Repository }

func NewService(repo Repository) *Service { return &Service{repo: repo} }

func (s *Service) Get(ctx context.Context, id int64) (Result, error) {
	if id <= 0 {
		return Result{}, ErrInvalid
	}
	r, err := s.repo.Get(ctx, id)
	if err != nil {
		return Result{}, err
	}
	expected, err := r.result()
	if err != nil || r.MatchID != id || r != expected {
		return Result{}, ErrConflict
	}
	return r, nil
}

func (s *Service) Settle(ctx context.Context, a Agreement) (Result, error) {
	want, err := a.result()
	if err != nil {
		return Result{}, err
	}
	writeErr := s.repo.InsertIfAbsent(ctx, want)
	if writeErr != nil || ctx.Err() != nil {
		// A timed-out insert may already have committed. Only the read may outlive the caller.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
	}
	got, err := s.Get(ctx, a.MatchID)
	if err != nil {
		return Result{}, errors.Join(writeErr, err)
	}
	if got != want {
		return Result{}, ErrConflict
	}
	return got, nil
}
