// Package workload plans visitor traffic only. It does not create rooms, send
// requests, infer membership or certify storage, latency or burst concurrency.
//
// Prepare Plan.Rooms once. For each generator use Plan.Part, RegisterNamed
// with Reader.Account and ConnectTo with Reader.Endpoint. Verify the session
// UID against the registration and pass all login partitions to Plan.Bind.
// Stream Reader.Events per connection. For each measured window pass the
// sealed logical coverage of each generator to Roster.CheckWindow.
package workload

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"time"
)

type Profile string
type Protocol string
type Kind string

const (
	G0      Profile = "G0"
	G1      Profile = "G1"
	H       Profile = "H"        // 25 Hz per hot reader
	HSpread Profile = "H-spread" // 1 Hz, staggered
	HBurst  Profile = "H-burst"  // 1 Hz, same phase
	S       Profile = "S"
	SSkew   Profile = "S-skew"

	TCP   Protocol = "tcp"
	WS    Protocol = "ws"
	Mixed Protocol = "mixed"

	Idle    Kind = "idle"
	Uniform Kind = "spread"
	Hot     Kind = "hot"
	Cold    Kind = "cold"
	Control Kind = "control"

	Keys          = 256
	LoginInterval = time.Second / 20
	BeatPeriod    = 5 * time.Second
)

// Readers excludes setup owners and H's two additional cold visitors.
// FirstRoom starts a reserved range of Keys+2 consecutive positive IDs.
type Config struct {
	Profile        Profile
	Readers, Gates int
	Protocol       Protocol
	Seed           uint64
	FirstRoom      int64
}

type Plan struct {
	config  Config
	readers []Reader
}

// Room describes a fixture, not a write. Setup logins use a separate phase
// before reader logins. Control is never a traffic target.
type Room struct {
	ID      int64
	Kind    Kind
	Owner   string
	LoginAt time.Duration
}

// Slot is a positive logical account index, independent of the session UID.
// Gate is zero based. LoginAt is relative to the common login epoch, not
// the measurement epoch used by Events.
type Reader struct {
	Slot                                 int64
	Account                              string
	LoginAt                              time.Duration
	Gate                                 int
	Protocol                             Protocol
	RoomID                               int64
	Kind                                 Kind
	DetailPeriod, DetailPhase, BeatPhase time.Duration
	heartbeatGroup, detailGroup          string
}

func (c Config) validate() error {
	if c.FirstRoom <= 0 || c.FirstRoom > math.MaxInt64-Keys-1 {
		return errors.New("invalid reserved room range")
	}
	// Even at 1 Hz each staggered reader needs a distinct nanosecond.
	if c.Readers <= 0 || c.Readers > int(time.Second/time.Nanosecond) || c.Protocol == Mixed && c.Readers%2 != 0 {
		return errors.New("invalid reader count or uneven mix")
	}
	switch c.Profile {
	case G0, G1:
		if c.Gates == 1 && (c.Protocol == Mixed || c.Protocol == TCP || c.Protocol == WS) {
			return nil
		}
	case H, HSpread, HBurst:
		if c.Gates == 2 && c.Protocol == Mixed && c.Readers%4 == 0 && c.Readers <= 128 {
			return nil
		}
	case S, SSkew:
		if c.Protocol == Mixed && (c.Gates == 1 || c.Gates == 2 || c.Gates == 4) {
			return nil
		}
	}
	return errors.New("unsupported profile, gate count or protocol")
}

func (c Config) hotRoom() bool {
	return c.Profile == H || c.Profile == HSpread || c.Profile == HBurst
}

func New(c Config) (*Plan, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	n := c.Readers
	if c.hotRoom() {
		n += 2
	}
	p := &Plan{config: c, readers: make([]Reader, n)}
	// Shuffle logical accounts, independent of registration order and actual UIDs.
	order := rand.New(rand.NewPCG(c.Seed, 0)).Perm(c.Readers)
	for rank, slot := range order {
		p.readers[rank] = c.reader(rank, slot)
	}
	for rank := c.Readers; rank < n; rank++ {
		p.readers[rank] = c.reader(rank, rank)
	}
	return p, nil
}

func (p *Plan) Rooms() []Room {
	c := p.config
	rooms := make([]Room, 0, Keys+1)
	add := func(key int, kind Kind) {
		rooms = append(rooms, Room{
			ID: c.FirstRoom + int64(key), Kind: kind,
			Owner: fmt.Sprintf("p1%013x", key), LoginAt: time.Duration(len(rooms)) * LoginInterval,
		})
	}
	switch {
	case c.hotRoom():
		add(0, Hot)
		add(Keys, Cold)
	case c.Profile == G1 || c.Profile == S || c.Profile == SSkew:
		for key := range Keys {
			if key == 0 && c.Profile == SSkew {
				add(key, Hot)
			} else {
				add(key, Uniform)
			}
		}
	}
	add(Keys+1, Control)
	return rooms
}

// Rotate within each full block of eight (four gates by two protocols).
// Each group of four still covers all four possible shards.
func stripe(key int) int {
	const paths = 8
	return key ^ ((key / paths) % paths)
}

func (c Config) target(rank int) (kind Kind, key, path int) {
	switch c.Profile {
	case G0:
		return Idle, 0, rank
	case G1, S:
		key = rank % Keys
		return Uniform, key, stripe(key) ^ (rank / Keys)
	case SSkew:
		// Each pair takes opposite protocols. Keep the hot path cycle
		// continuous: the 255-key cycle already shifts each other key
		// by one path per visit. Only permute complete blocks of keys.
		path = rank / 2
		if rank%2 == 0 {
			return Hot, 0, path ^ 1
		}
		key = path % (Keys - 1)
		if key < Keys-8 {
			key = stripe(key)
		}
		return Uniform, key + 1, path
	default:
		if rank >= c.Readers {
			return Cold, Keys, rank - c.Readers
		}
		return Hot, 0, rank
	}
}

func (c Config) reader(rank, slot int) Reader {
	kind, key, path := c.target(rank)
	r := Reader{
		Slot: int64(slot) + 1, Account: fmt.Sprintf("p0%013x", slot),
		LoginAt: time.Duration(rank) * LoginInterval,
		Gate:    path % c.Gates, Protocol: c.Protocol, Kind: kind,
	}
	if c.Protocol == Mixed {
		// Alternate within each pass and invert on the next pass per gate.
		r.Protocol = [2]Protocol{TCP, WS}[(r.Gate^(path/c.Gates))&1]
	}
	if kind == Cold {
		r.Account = fmt.Sprintf("p2%013x", rank-c.Readers)
	}
	r.heartbeatGroup = string(r.Protocol) + "/heartbeat"
	if kind != Idle {
		r.detailGroup = string(r.Protocol) + "/detail/" + string(kind)
		r.RoomID = c.FirstRoom + int64(key)
		r.DetailPeriod = time.Second
		switch {
		case kind == Cold:
			r.DetailPeriod = time.Second / 5
			r.DetailPhase = time.Duration(rank-c.Readers) * 100 * time.Millisecond
		case c.Profile != HBurst:
			if c.Profile == H {
				r.DetailPeriod = time.Second / 25
			}
			r.DetailPhase = r.DetailPeriod * time.Duration(rank) / time.Duration(c.Readers)
		}
	}
	r.BeatPhase = beatPhase(c.Seed, r)
	return r
}

func beatPhase(seed uint64, r Reader) time.Duration {
	phase := time.Duration(rand.NewPCG(seed, uint64(r.Slot)).Uint64() % uint64(BeatPeriod))
	if d := r.DetailPeriod; d != 0 {
		// Use the middle half of a detail interval, including at wraparound.
		interval := phase - phase%d
		phase = (r.DetailPhase + interval + d/4 + phase%(d/2)) % BeatPeriod
	}
	return phase
}

func (p *Plan) canSplit(total int) bool {
	return len(p.readers) >= total && (total == 1 || total == 2 && p.config.Profile != HBurst)
}

// Give each generator one of each adjacent pair. Rotate sides to avoid
// pinning hot readers, a gate or a protocol to a generator.
func driver(rank, total int) int {
	return bits.OnesCount(uint(rank)) % total
}

// Part returns login-ordered readers for one zero-based generator. The
// partitions preserve all offsets. Never restart the login clock per part.
func (p *Plan) Part(index, total int) ([]Reader, error) {
	if !p.canSplit(total) || index < 0 || index >= total {
		return nil, errors.New("invalid generator partition")
	}
	out := make([]Reader, 0, (len(p.readers)+total-1)/total)
	for rank, r := range p.readers {
		if driver(rank, total) == index {
			out = append(out, r)
		}
	}
	return out, nil
}
