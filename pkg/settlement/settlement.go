// Package settlement arbitrates trusted PvP results and projects confirmed grants.
package settlement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
)

var (
	ErrInvalid     = errors.New("invalid match agreement")
	ErrConflict    = errors.New("conflicting business key or evidence")
	ErrNotFound    = errors.New("registration not found")
	ErrPending     = errors.New("outcome pending")
	ErrCancelled   = errors.New("cancelled")
	ErrArbitration = errors.New("arbitration required")
)

const (
	Pending     = "pending"
	Settled     = "settled"
	Cancelled   = "cancelled"
	Revoking    = "revoking"
	Arbitration = "arbitration"
)

// A match has one authorized generation and one terminal operation.
// A replacement authority cannot sign for an abandoned match.
type Terms struct {
	MatchID      int64  `json:"match_id"`
	Generation   int64  `json:"generation"`
	PlayerA      int64  `json:"player_a"`
	PlayerB      int64  `json:"player_b"`
	Rule         string `json:"rule"`
	Points       int64  `json:"points"`
	Epoch        int64  `json:"epoch"`
	BootID       string `json:"boot_id"`
	ActivationID string `json:"activation_id"`
	Version      int64  `json:"version"`
}

func (t Terms) Valid() bool {
	return t.MatchID > 0 && t.Generation > 0 && t.PlayerA > 0 && t.PlayerB > 0 && t.PlayerA != t.PlayerB &&
		t.Rule == "zero-sum-v1" && t.Points > 0 && t.Epoch > 0 && strings.TrimSpace(t.BootID) != "" &&
		strings.TrimSpace(t.ActivationID) != "" && t.Version > 0 && t.Version < math.MaxInt64
}

type Agreement struct {
	Terms
	Winner int64 `json:"winner"`
}

type Result struct {
	Agreement
	DeltaA int64 `json:"delta_a"`
	DeltaB int64 `json:"delta_b"`
}

func (a Agreement) result() (Result, error) {
	if !a.Valid() {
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

type Match struct {
	Terms
	Key    string  `json:"evidence_key"`
	State  string  `json:"state"`
	Result *Result `json:"result,omitempty"`
	Digest string  `json:"digest,omitempty"`
}

func (m Match) digest(winner int64) string {
	// The canonical input contains only strings and integers.
	b, _ := json.Marshal(struct {
		Key string
		Agreement
	}{m.Key, Agreement{m.Terms, winner}})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (m Match) check(a Agreement) (Result, error) {
	if m.Terms != a.Terms {
		return Result{}, ErrConflict
	}
	r, err := a.result()
	if err != nil {
		return Result{}, err
	}
	switch m.State {
	case Pending:
	case Settled:
		if m.Result == nil || *m.Result != r || m.Digest != m.digest(a.Winner) {
			return Result{}, ErrConflict
		}
	case Revoking:
		return Result{}, ErrPending
	case Cancelled:
		return Result{}, ErrCancelled
	case Arbitration:
		return Result{}, ErrArbitration
	default:
		return Result{}, ErrConflict
	}
	return r, nil
}

type Service struct {
	db       *pg.DB
	scope    string
	evidence *Evidence
}

func (s *Service) key(t Terms) string {
	return fmt.Sprintf("%s/pvp/%d/%d", s.scope, t.MatchID, t.Generation)
}

// Register confirms the SQL discovery row before creating the single-key entity.
func (s *Service) Register(ctx context.Context, t Terms) (Match, error) {
	if s.evidence == nil || !t.Valid() {
		return Match{}, ErrInvalid
	}
	if err := s.insert(ctx, t); err != nil {
		return Match{}, errors.Join(ErrPending, err)
	}
	m, err := s.Get(ctx, t.MatchID)
	if err != nil {
		return Match{}, err
	}
	if m.Terms != t {
		return Match{}, ErrConflict
	}
	if m.State != Pending {
		return m, nil
	}
	if err = s.evidence.prepare(ctx, m); err != nil {
		return Match{}, s.evidenceError(ctx, m, err)
	}
	return s.Get(ctx, t.MatchID)
}

func (s *Service) Settle(ctx context.Context, a Agreement) (Result, error) {
	if s.evidence == nil {
		return Result{}, ErrInvalid
	}
	if _, err := a.result(); err != nil {
		return Result{}, err
	}
	m, err := s.Get(ctx, a.MatchID)
	if err != nil {
		return Result{}, err
	}
	r, err := m.check(a)
	if err != nil || m.State == Settled {
		return r, err
	}
	if err = s.evidence.seal(ctx, m, a.Winner); err != nil {
		return Result{}, s.evidenceError(ctx, m, err)
	}
	return s.confirm(ctx, r)
}

// A Mongo tombstone fences writes before PostgreSQL confirms cancellation.
func (s *Service) evidenceError(ctx context.Context, m Match, err error) error {
	if !errors.Is(err, ErrCancelled) {
		return err
	}
	current, readErr := s.Get(ctx, m.MatchID)
	if readErr != nil || current.Terms != m.Terms || current.State != Cancelled {
		return errors.Join(ErrPending, readErr)
	}
	return ErrCancelled
}

func (s *Service) confirm(ctx context.Context, r Result) (Result, error) {
	writeErr := s.finalize(ctx, r)
	if writeErr == nil {
		return r, nil
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	m, err := s.Get(check, r.MatchID)
	if err != nil || m.State == Pending {
		return Result{}, errors.Join(ErrPending, writeErr, err)
	}
	return m.check(r.Agreement)
}
