package workload

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"iter"
	"math"
	"time"
)

const Width = 30 * time.Second

type Operation string

const (
	Heartbeat Operation = "heartbeat"
	Detail    Operation = "detail"
)

// Event.Due is relative to a shared monotonic epoch including warmup.
// Send heartbeats with the current Unix time, not Due. Count every event,
// including unsent ones; never replay a missed slot.
type Event struct {
	Due    time.Duration
	Op     Operation
	RoomID int64
	Group  string
}

// Endpoint returns the two independent arguments for client.ConnectTo.
func (r Reader) Endpoint() (gate, protocol string) {
	return [4]string{"gate-a", "gate-b", "gate-c", "gate-d"}[r.Gate], string(r.Protocol)
}

func (r Reader) Planned() int {
	n := int(Width / BeatPeriod)
	if r.DetailPeriod > 0 {
		n += int(Width / r.DetailPeriod)
	}
	return n
}

func validStart(start time.Duration) bool {
	return start >= 0 && start%Width == 0 && start <= math.MaxInt64-Width
}

var errSchedule = errors.New("invalid window or reader schedule")

func (r Reader) validSchedule(start time.Duration) bool {
	if !validStart(start) || r.heartbeatGroup == "" || r.BeatPhase < 0 || r.BeatPhase >= BeatPeriod {
		return false
	}
	switch r.DetailPeriod {
	case 0:
		return r.Kind == Idle && r.RoomID == 0
	case time.Second, time.Second / 5, time.Second / 25:
		return r.RoomID > 0 && r.detailGroup != "" && r.DetailPhase >= 0 && r.DetailPhase < r.DetailPeriod &&
			r.BeatPhase%r.DetailPeriod != r.DetailPhase
	default:
		return false
	}
}

// Events merges two independent periodic streams for [start,start+Width).
// Iterate one window per reader, starting at zero. The first four windows
// normally warm up the system. No cursor depends on actual send times.
func (r Reader) Events(start time.Duration) (iter.Seq[Event], error) {
	if !r.validSchedule(start) {
		return nil, errSchedule
	}
	return timeline{r, start}.events, nil
}

type timeline struct {
	reader Reader
	start  time.Duration
}

func (line timeline) events(yield func(Event) bool) {
	r, start := line.reader, line.start
	beat, read := r.BeatPhase, r.DetailPhase
	if r.DetailPeriod == 0 {
		read = Width
	}
	for beat < Width || read < Width {
		if beat < read {
			if !yield(Event{Due: start + beat, Op: Heartbeat, Group: r.heartbeatGroup}) {
				return
			}
			beat += BeatPeriod
		} else {
			if !yield(Event{Due: start + read, Op: Detail, RoomID: r.RoomID, Group: r.detailGroup}) {
				return
			}
			read += r.DetailPeriod
		}
	}
}

// Login binds an actual positive session UID to the slot that registered
// the account. Keep the mapping in memory, out of reports and metric labels.
type Login struct {
	Slot int64
	UID  int64 `json:"-"`
}

type assignment struct {
	reader *Reader
	driver int
	bound  bool
}

type Roster struct {
	byUID  map[int64]*Reader
	bySlot []assignment
	parts  int
}

// Bind accepts one unordered list per generator, in Part index order.
// Only the complete, disjoint union may start measuring.
func (p *Plan) Bind(parts ...[]Login) (*Roster, error) {
	if !p.canSplit(len(parts)) {
		return nil, errors.New("invalid login partition count")
	}
	n := len(p.readers)
	roster := &Roster{byUID: make(map[int64]*Reader, n), bySlot: make([]assignment, n+1), parts: len(parts)}
	for rank := range p.readers {
		r := &p.readers[rank]
		roster.bySlot[r.Slot] = assignment{reader: r, driver: driver(rank, len(parts))}
	}
	for i, logins := range parts {
		for _, login := range logins {
			slot := login.Slot
			if slot <= 0 || slot > int64(n) || login.UID <= 0 || roster.byUID[login.UID] != nil {
				return nil, errors.New("invalid slot or repeated session identity")
			}
			a := &roster.bySlot[slot]
			if a.driver != i || a.bound {
				return nil, errors.New("repeated or misplaced login")
			}
			a.bound = true
			roster.byUID[login.UID] = a.reader
		}
	}
	if len(roster.byUID) != n {
		return nil, errors.New("missing logins")
	}
	return roster, nil
}

// Lookup is for actual session UIDs. Pass only the returned logical Slot
// to the meter. Never derive routing, phases or account names from the UID.
func (r *Roster) Lookup(uid int64) (Reader, bool) {
	reader, ok := r.byUID[uid]
	if !ok {
		return Reader{}, false
	}
	return *reader, true
}

// Coverage matches windows.Coverage by value without importing a meter.
// UID is the logical Slot. OK includes successfully validated heartbeats.
type Coverage struct {
	UID                                                       int64 `json:",string"`
	Digest                                                    string
	Planned, OK                                               int
	Business, BusinessOK                                      int
	Path                                                      string
	Refused, WarmBeat, WarmOK, WarmMissedBusy, WarmMissedLate int
}

// CheckWindow compares one sealed list per generator against the original
// schedule, including misses. Require a heartbeat and, where applicable,
// a verified detail reply per reader. Group budgets, drops and timing
// remain separate checks by the meter.
func (r *Roster) CheckWindow(start time.Duration, parts ...[]Coverage) error {
	if !validStart(start) || len(parts) != r.parts || r.parts == 0 {
		return errors.New("invalid window or driver count")
	}
	seen := make([]bool, len(r.bySlot))
	count := 0
	for i, rows := range parts {
		for _, v := range rows {
			slot := v.UID
			if slot <= 0 || slot >= int64(len(seen)) || seen[slot] || r.bySlot[slot].driver != i {
				return errors.New("unknown, repeated or misplaced coverage")
			}
			if !r.bySlot[slot].reader.matches(start, v) {
				return errors.New("wrong schedule or missing per-reader response")
			}
			seen[slot] = true
			count++
		}
	}
	if count != len(r.byUID) {
		return errors.New("missing reader coverage")
	}
	return nil
}

func (r Reader) matches(start time.Duration, v Coverage) bool {
	const beats = int(Width / BeatPeriod)
	if v.Planned != r.Planned() || v.Business != v.Planned-beats ||
		v.BusinessOK < 0 || v.BusinessOK > v.Business || v.Refused < 0 || v.Refused > v.Business-v.BusinessOK || v.Business > 0 && v.BusinessOK == 0 && v.Refused != v.Business ||
		v.OK <= v.BusinessOK || v.OK-v.BusinessOK > beats {
		return false
	}
	if v.Path != "" && v.Path != r.detailGroup && (v.Business != 0 || v.Path != r.heartbeatGroup) {
		return false
	}
	events, err := r.Events(start)
	if err != nil {
		return false
	}
	// Same encoding as the meter: uint64 nanoseconds, then a NUL-terminated group.
	h := sha256.New()
	var stamp [8]byte
	for e := range events {
		binary.BigEndian.PutUint64(stamp[:], uint64(e.Due))
		h.Write(stamp[:])
		h.Write([]byte(e.Group))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)) == v.Digest
}
