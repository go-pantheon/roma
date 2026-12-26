package windows

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
)

var (
	ErrDisconnect = errors.New("unexpected disconnect: stop sending and reconcile")
	ErrEvidence   = errors.New("invalid or incomplete load evidence")
)

type cursor struct {
	id              int64
	due             time.Duration
	protocol, group string
}

type ledger struct {
	Coverage
	digest  hash.Hash
	stamp   [8]byte
	hot     bool
	lastHot time.Duration
}

type frame struct {
	start                     time.Duration
	planned, completed, drops int
	users                     map[int64]*ledger
	groups                    map[string]*Group
	bursts                    map[time.Duration]*Burst
	batch                     batch
}

func newFrame(start time.Duration) *frame {
	return &frame{start: start, users: make(map[int64]*ledger), groups: make(map[string]*Group), bursts: make(map[time.Duration]*Burst)}
}

// Stream accepts concurrent producers. Only the oldest unsealed window and
// its immediate successor can be live. Call Seal in order, then Close.
type Stream struct {
	mu           sync.Mutex
	identity     Identity
	last         map[int64]cursor
	live         map[int]*frame
	next         int
	warming      int
	closed, lost bool
	err          error
}

func (c Config) valid() bool {
	if strings.TrimSpace(c.Plan) == "" || strings.TrimSpace(c.Run) == "" || strings.TrimSpace(c.Driver) == "" ||
		c.Origin <= 0 || c.Warmup < 0 || c.Windows < 1 || int64(c.Windows) > int64((math.MaxInt64-c.Warmup)/Width) || len(c.UIDs) == 0 {
		return false
	}
	seen := make(map[int64]bool, len(c.UIDs))
	for _, uid := range c.UIDs {
		if uid <= 0 || seen[uid] {
			return false
		}
		seen[uid] = true
	}
	return true
}

func New(c Config) (*Stream, error) {
	if !c.valid() {
		return nil, ErrEvidence
	}
	s := &Stream{identity: c.Identity, last: make(map[int64]cursor, len(c.UIDs)), live: make(map[int]*frame)}
	for _, uid := range c.UIDs {
		s.last[uid] = cursor{}
	}
	return s, nil
}

func (s *Stream) invalid() error {
	s.err = ErrEvidence
	return s.err
}

func (s *Stream) index(due time.Duration) int {
	if due < s.identity.Warmup {
		return -1
	}
	return int((due - s.identity.Warmup) / Width)
}

func (s *Stream) window(i int) *frame {
	if i < s.next || i >= s.identity.Windows || i > s.next+1 {
		return nil
	}
	f := s.live[i]
	if f == nil {
		f = newFrame(s.identity.Warmup + time.Duration(i)*Width)
		s.live[i] = f
	}
	return f
}

// Ticket is the unique terminal-event handle for a planned operation.
// Retain it after a timeout only while a late reply could still arrive.
type Ticket struct{ *request }

type request struct {
	stream          *Stream
	slot            meter.Slot
	uid             int64
	index           int
	done, awaitLate bool
}

// Begin registers one planned slot, even when the scheduler will skip it.
// IDs increase per logical UID. Due, Sent and End are monotonic offsets
// from the same local zero. A UID stays on one protocol for the run.
func (s *Stream) Begin(uid int64, slot meter.Slot) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lost {
		return nil, ErrDisconnect
	}
	prev, ok := s.last[uid]
	protocol, _, _ := strings.Cut(slot.Group, "/")
	if s.err != nil || s.closed || !ok || slot.ID <= prev.id || slot.Due < prev.due || !validGroup(slot.Group) ||
		prev.protocol != "" && prev.protocol != protocol || slot.Due == prev.due && slot.Group == prev.group {
		return nil, s.invalid()
	}
	i := s.index(slot.Due)
	if i < 0 {
		if s.next != 0 {
			return nil, s.invalid()
		}
		s.warming++
	} else {
		f := s.window(i)
		if f == nil {
			return nil, s.invalid()
		}
		if !f.plan(uid, slot, s.identity.Burst) {
			return nil, s.invalid()
		}
	}
	s.last[uid] = cursor{slot.ID, slot.Due, protocol, slot.Group}
	return &Ticket{&request{stream: s, uid: uid, slot: slot, index: i}}, nil
}

func (f *frame) plan(uid int64, slot meter.Slot, burst bool) bool {
	u := f.users[uid]
	if u == nil {
		u = &ledger{Coverage: Coverage{UID: uid}, digest: sha256.New()}
		f.users[uid] = u
	}
	// Fixed-size due followed by a NUL-terminated, validated ASCII group.
	binary.BigEndian.PutUint64(u.stamp[:], uint64(slot.Due))
	u.digest.Write(u.stamp[:])
	u.digest.Write([]byte(slot.Group + "\x00"))
	u.Planned++
	if business(slot.Group) {
		u.Path = slot.Group
		u.Business++
	}
	if u.Path == "" {
		u.Path = slot.Group
	}
	f.planned++
	if f.groups[slot.Group] == nil {
		g := newGroup(slot.Group, f.start)
		f.groups[slot.Group] = &g
	}
	if burst && strings.HasSuffix(slot.Group, "/detail/hot") {
		// Each batch must contain each distinct hot reader exactly once.
		if u.hot && slot.Due == u.lastHot {
			return false
		}
		u.hot, u.lastHot = true, slot.Due
		b := f.bursts[slot.Due]
		if b == nil {
			if len(f.bursts) >= int(Width/time.Second) {
				return false
			}
			b = &Burst{Due: slot.Due}
			f.bursts[slot.Due] = b
		}
		b.Planned++
	}
	return true
}

// Record consumes the ticket exactly once. In addition to meter outcomes,
// use busy and full for correlated room refusals and mismatch or duplicate
// for protocol errors. Do not submit a second terminal event. An unknown
// stream loss is a disconnect, never a rejection or late response.
func (t *Ticket) Record(e meter.Event) error {
	if t == nil || t.request == nil {
		return ErrEvidence
	}
	s := t.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.err != nil || t.done || !validEvent(t.slot, e) {
		return s.invalid()
	}
	t.done = true
	t.awaitLate = e.Outcome == "timeout"
	if t.index < 0 {
		s.warming--
	} else {
		f := s.live[t.index]
		if f == nil {
			return s.invalid()
		}
		if err := f.record(t.uid, t.slot, e); err != nil {
			return s.invalid()
		}
	}
	if e.Outcome == "disconnect" {
		s.lost = true
		return ErrDisconnect
	}
	return nil
}

func validEvent(slot meter.Slot, e meter.Event) bool {
	if slot.ID != e.ID || e.End < slot.Due {
		return false
	}
	switch e.Outcome {
	case "missed_busy", "missed_late":
		return e.Sent == 0
	case "ok", "busy", "full", "rejected", "error", "timeout", "disconnect", "mismatch", "duplicate":
		return e.Sent >= slot.Due && e.Sent-slot.Due < limit(slot.Group) && e.End >= e.Sent &&
			(e.Outcome != "timeout" || e.End-slot.Due >= limit(slot.Group))
	default:
		return false
	}
}

func (f *frame) record(uid int64, slot meter.Slot, e meter.Event) error {
	g := f.groups[slot.Group]
	f.completed++
	elapsed := e.End - slot.Due
	if g.dispatch(slot.Due, e) {
		if b := f.bursts[slot.Due]; b != nil && strings.HasSuffix(slot.Group, "/detail/hot") {
			if b.Sent == 0 {
				b.First = e.Sent
			}
			b.Sent++
			b.First = min(b.First, e.Sent)
			b.Last = max(b.Last, e.Sent)
		}
	}
	if e.Outcome == "disconnect" {
		f.drops++
		g.Disconnects++
		g.Planned++
		g.Errors++
		return nil
	}
	if elapsed <= limit(slot.Group) || e.Outcome == "mismatch" || e.Outcome == "duplicate" {
		switch e.Outcome {
		case "ok":
			u := f.users[uid]
			u.OK++
			if business(slot.Group) {
				u.BusinessOK++
			}
		case "busy":
			g.Busy++
			f.users[uid].Refused++
		case "full":
			g.Full++
			f.users[uid].Refused++
		case "mismatch":
			g.Mismatch++
		case "duplicate":
			g.Duplicate++
		}
	}
	switch e.Outcome {
	case "busy", "full":
		e.Outcome = "rejected"
	case "mismatch", "duplicate":
		g.Planned++
		g.Errors++
		return nil
	}
	if operation(slot.Group) == "flow" {
		g.flow(e.Outcome, elapsed)
		return nil
	}
	return f.batch.add(f, slot, e)
}

// A whole apply/approve/leave flow has a separate two-second deadline.
// Its steps remain ordinary one-second requests in their own groups.
func (g *Group) flow(outcome string, elapsed time.Duration) {
	g.Planned++
	switch {
	case outcome == "missed_busy":
		g.MissedBusy++
	case outcome == "missed_late":
		g.MissedLate++
	case outcome == "timeout":
		g.Timeout++
	case elapsed > 2*time.Second:
		g.Timeout++
		g.Late++
	case outcome == "ok":
		g.OK++
		g.Histogram[bucket(elapsed)]++
		g.Max = max(g.Max, elapsed)
	case outcome == "rejected":
		g.Rejected++
	default:
		g.Errors++
	}
}

// Diagnostic is append-only evidence keyed to the original window.
// Persist separately when Sealed is true. Index -1 denotes warmup.
type Diagnostic struct {
	Identity
	Index   int
	UID     int64 `json:",string"`
	ID      int64
	Group   string
	Elapsed time.Duration
	Sealed  bool
}

func (t *Ticket) Late(end time.Duration) (Diagnostic, error) {
	if t == nil || t.request == nil {
		return Diagnostic{}, ErrEvidence
	}
	s := t.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	if !t.awaitLate || end < t.slot.Due || end-t.slot.Due <= limit(t.slot.Group) {
		return Diagnostic{}, s.invalid()
	}
	t.awaitLate = false
	if f := s.live[t.index]; f != nil {
		f.groups[t.slot.Group].Late++
	}
	return Diagnostic{Identity: s.identity, Index: t.index, UID: t.uid, ID: t.slot.ID, Group: t.slot.Group, Elapsed: end - t.slot.Due, Sealed: t.index < s.next}, nil
}

// Disconnect records an unexpected loss between calls, including immediately
// after an explicit refusal. Use Record with disconnect for a lost call.
func (s *Stream) Disconnect(uid int64, at time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.last[uid]; !ok || at < 0 || s.closed || s.lost {
		return s.invalid()
	}
	if i := s.index(at); i >= 0 {
		f := s.window(i)
		if f == nil {
			return s.invalid()
		}
		f.drops++
	}
	s.lost = true
	return ErrDisconnect
}

// Seal is the caller's completion barrier. expected comes independently
// from the frozen plan, including heartbeats and unsent slots.
func (s *Stream) Seal(index, expected int) (Window, error) {
	f, err := s.detach(index, expected)
	if err != nil {
		return Window{}, err
	}
	// No producer can reach the detached frame. Sorting large rosters and
	// computing percentiles must not block sends in the following window.
	w := Window{Identity: s.identity, Index: index, Start: f.start, Resolution: Bucket, Drops: f.drops,
		Users: make([]Coverage, 0, len(f.users)), Groups: make([]Group, 0, len(f.groups))}

	for _, id := range slices.Sorted(maps.Keys(f.users)) {
		u := f.users[id]
		if u.hot {
			w.BurstReaders++
		}
		u.Digest = hex.EncodeToString(u.digest.Sum(nil))
		w.Users = append(w.Users, u.Coverage)
	}
	for _, name := range slices.Sorted(maps.Keys(f.groups)) {
		g := f.groups[name]
		g.finish()
		w.Groups = append(w.Groups, *g)
	}
	for _, due := range slices.Sorted(maps.Keys(f.bursts)) {
		w.Bursts = append(w.Bursts, *f.bursts[due])
	}
	return w, nil
}

func (s *Stream) detach(index, expected int) (*frame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.live[index]
	if s.err != nil || s.closed || s.warming != 0 || index != s.next || f == nil || f.planned != expected || f.completed != expected || len(f.users) != len(s.last) {
		return nil, s.invalid()
	}
	if err := f.batch.flush(f); err != nil {
		return nil, s.invalid()
	}
	delete(s.live, index)
	s.next++
	return f, nil
}

// Close verifies the trailing window too. Check every Window.Passed
// independently of evidence completeness.
func (s *Stream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.lost {
		return ErrDisconnect
	}
	if s.next != s.identity.Windows {
		return s.invalid()
	}
	return s.err
}
