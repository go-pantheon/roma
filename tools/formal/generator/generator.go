// Package generator executes one fixed visitor partition. The caller prepares
// rooms and credentials, freezes inputs, and persists detached meter windows.
// Run neither creates fixtures nor retries a failed operation.
package generator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"sync"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

const (
	Warmup     = 2 * time.Minute
	MinWindows = 10
)

var (
	ErrLate      = errors.Join(context.DeadlineExceeded, errors.New("confirmed late reply"))
	ErrSetup     = errors.New("invalid or incomplete generator preparation")
	ErrLogin     = errors.New("reader registration or login failed")
	ErrIdentity  = errors.New("session identity or visitor view mismatch")
	ErrUnknown   = errors.New("unconfirmed exchange: stop and reconcile")
	ErrOutput    = errors.New("window delivery failed")
	ErrThreshold = errors.New("steady-state window failed")
	ErrClose     = errors.New("session close failed")
	errGate      = errors.New("gate handshake failed")
)

// Fixture uses RoomType, OwnerUID and CreatedAt from the independent
// preparation receipt keyed by RoomID. Keep the actual UID in memory.
type Fixture struct {
	Type      int64
	Owner     int64 `json:"-"`
	CreatedAt int64
}

// Supply every Plan.Rooms fixture including Control. Set Parts to one or
// two and Index to its zero-based partition number. Use a unique RunID per
// run, shared by the pair. HBurst requires a single generator.
// LoginAt and Origin are common absolute times across both drivers. Allow
// time for all logins and Join before Origin, the start of warmup.
type Config struct {
	Plan                  workload.Config
	Rooms                 map[int64]Fixture `json:"-"`
	ServerID              int64
	RunID                 [16]byte
	LoginAt, Origin       time.Time
	Index, Parts, Windows int
}

// Ready is private, transient coordinator input. Never log or persist it.
type Ready struct {
	Identity    windows.Identity
	LoginOrigin int64
	Fixtures    [32]byte
	Logins      []workload.Login `json:"-"`
}

// Hooks run serially and must honor cancellation. Dual drivers exchange
// Ready before warmup. Publish persists the raw local window and returns
// the aligned peer window (nil for solo). Neither callback may mutate its
// inputs. Cancel both drivers together if either stops.
type Hooks struct {
	Ready    func(context.Context, windows.Identity, []Binding) error
	Observed func(context.Context, windows.Window, map[int64]int64) error
	Join     func(context.Context, Ready) (Ready, error)
	Publish  func(context.Context, windows.Window) (*windows.Window, error)
}

// Point identifies a planned call by logical slot, never by session UID.
// Window -1 denotes warmup and -2 denotes preparation.
type Point struct {
	Stage, Group, Outcome string
	Late                  bool
	Slot, ID              int64
	Window                int
	Due, Sent, End        time.Duration
}

type Counts struct {
	Planned, OK, Busy, Full, Timeout, Errors, MissedBusy, MissedLate, Late int64
}

// Remaining includes future slots on an interrupted run. Late is a subset
// of Timeout. An interrupted window is never published as a complete sample.
func (c Counts) Remaining() int64 {
	return c.Planned - c.OK - c.Busy - c.Full - c.Timeout - c.Errors - c.MissedBusy - c.MissedLate
}

// Report retains counters, not a history of windows. Meter contains logical
// slots for windows.NewComparison. Sealed counts completed local frames even
// when delivery or peer validation subsequently failed. With Slot zero,
// Failure describes a coordinator step rather than a reader.
type Report struct {
	Meter                                        windows.Config
	LoggedIn, Closed, SetupBeats, Sealed, Failed int
	Tail, TailOK                                 int
	Warm, Measured                               Counts
	Failure, FirstRefusal, FirstMiss             *Point
}

type session interface {
	UID() int64
	Login(context.Context, bool) error
	Heartbeat(context.Context) error
	MeasuredHeartbeat(context.Context) error
	MeasuredRoomDetail(context.Context, int64, *msg.SCRoomDetail) error
	Close() error
}

type clock interface {
	Now() time.Time
	Wait(context.Context, time.Time) error
}
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }
func (wallClock) Wait(ctx context.Context, due time.Time) error {
	delay := time.Until(due)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

type dependencies struct {
	clock
	open   func(context.Context, workload.Reader) (session, int64, error)
	events func(workload.Reader, time.Duration) (iter.Seq[workload.Event], error)
}

// Run uses only the local account service and workload's allowlisted Gate
// slots and transports. Inspect the report even when Run returns an error.
// Sent measures dispatch into the client, not the time bytes hit the wire.
// A synchronized burst is observational only.
func Run(ctx context.Context, c Config, keys *client.Credentials, h Hooks) (Report, error) {
	if keys == nil {
		return Report{}, ErrSetup
	}
	d := dependencies{clock: wallClock{}, events: workload.Reader.Events}
	d.open = func(ctx context.Context, r workload.Reader) (session, int64, error) {
		account, err := client.RegisterNamed(ctx, "local", r.Account)
		if err != nil {
			return nil, 0, ErrLogin
		}
		gate, protocol := r.Endpoint()
		connect := client.ConnectTo
		if h.Ready != nil {
			connect = client.ConnectObserved
		}
		s, err := connect(ctx, gate, protocol, account, keys, c.ServerID)
		if err != nil {
			return nil, 0, errGate
		}
		return s, account.UID(), nil
	}
	return run(ctx, c, h, d)
}

type batch struct {
	dependencies
	cfg          Config
	hooks        Hooks
	plan         *workload.Plan
	views        map[int64]*msg.SCRoomDetail
	owners       map[int64]bool
	fixtures     [32]byte
	start, login time.Time
	stream       *windows.Stream
	roster       *workload.Roster
	expected     int
	workers      []*worker
	ready        chan workload.Login
	bound        chan struct{}
	report       Report
}

func prepare(c Config, h Hooks, d dependencies) (*batch, error) {
	now := d.Now()
	if c.ServerID <= 0 || c.RunID == [16]byte{} || c.Windows < MinWindows || c.Windows > int(24*time.Hour/windows.Width) ||
		c.Plan.Readers > 1+int(c.Origin.Sub(c.LoginAt)/workload.LoginInterval) ||
		c.LoginAt.Before(now) || !c.Origin.After(c.LoginAt) || !h.valid(c.Parts) || (c.Parts == 2) != (h.Join != nil) {
		return nil, ErrSetup
	}
	p, err := workload.New(c.Plan)
	if err != nil {
		return nil, ErrSetup
	}
	rr, err := p.Part(c.Index, c.Parts)
	if err != nil {
		return nil, ErrSetup
	}
	all, err := p.Part(0, 1)
	if err != nil || !c.Origin.After(c.LoginAt.Add(all[len(all)-1].LoginAt)) {
		return nil, ErrSetup
	}
	b := &batch{dependencies: d, cfg: c, hooks: h, plan: p, views: map[int64]*msg.SCRoomDetail{}, owners: map[int64]bool{},
		start: now.Add(c.Origin.Sub(now)), login: now.Add(c.LoginAt.Sub(now)),
		ready: make(chan workload.Login, len(rr)), bound: make(chan struct{})}
	planID, err := b.prepareRooms()
	if err != nil {
		return nil, err
	}
	b.report.Meter.Identity = windows.Identity{Plan: planID, Run: hex.EncodeToString(c.RunID[:]), Driver: driver(c.Index), Origin: c.Origin.UnixNano(),
		Warmup: Warmup, Windows: c.Windows, Burst: c.Plan.Profile == workload.HBurst}
	for _, r := range rr {
		b.report.Meter.UIDs = append(b.report.Meter.UIDs, r.Slot)
		b.expected += r.Planned()
		b.workers = append(b.workers, &worker{batch: b, reader: r, done: make(chan int, 1)})
	}
	b.stream, err = windows.New(b.report.Meter)
	if err != nil {
		return nil, ErrSetup
	}
	return b, nil
}

func driver(i int) string { return "load-" + strconv.Itoa(i) }

func (b *batch) prepareRooms() (string, error) {
	c := b.cfg
	// Cold replays normalize actual owner UIDs and creation timestamps.
	// Peers in the same run must agree on those values too.
	normalized := fmt.Appendf(nil, "visitor-v1/%+v/%d", c.Plan, c.ServerID)
	var actual []byte
	rooms := b.plan.Rooms()
	if len(c.Rooms) != len(rooms) {
		return "", ErrSetup
	}
	for _, room := range rooms {
		f := c.Rooms[room.ID]
		if f.Type <= 0 || f.Owner <= 0 || b.owners[f.Owner] || f.CreatedAt <= 0 || f.CreatedAt > c.LoginAt.Unix() {
			return "", ErrSetup
		}
		b.owners[f.Owner] = true
		normalized = fmt.Appendf(normalized, "/%d/%d", room.ID, f.Type)
		actual = fmt.Appendf(actual, "/%d/%d/%d", room.ID, f.Owner, f.CreatedAt)
		if room.Kind == workload.Control {
			continue
		}
		basic := &msg.RoomBasicProto{Id: room.ID, RoomType: f.Type, CreatedAt: f.CreatedAt, Creator: &msg.UserBasicProto{Id: strconv.FormatInt(f.Owner, 10)}}
		b.views[room.ID] = &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: &msg.RoomProto{Basic: basic}}
	}
	b.fixtures = sha256.Sum256(actual)
	sum := sha256.Sum256(normalized)
	return hex.EncodeToString(sum[:]), nil
}

func run(ctx context.Context, c Config, h Hooks, d dependencies) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	b, err := prepare(c, h, d)
	if err != nil {
		return Report{}, err
	}
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var wg sync.WaitGroup
	for _, w := range b.workers {
		wg.Go(func() { w.run(live, stop) })
	}
	if err := b.coordinate(live); err != nil {
		stop(err)
	}
	wg.Wait()
	for _, w := range b.workers {
		b.report.collect(w)
	}
	closeErr := b.stream.Close()
	switch {
	case ctx.Err() != nil:
		return b.report, ctx.Err()
	case context.Cause(live) != nil:
		return b.report, context.Cause(live)
	case closeErr != nil || b.report.Measured.Remaining() != 0 || b.report.Warm.Remaining() != 0:
		return b.report, windows.ErrEvidence
	case b.report.TailOK != len(b.workers):
		return b.report, ErrUnknown
	case b.report.Closed != len(b.workers):
		return b.report, ErrClose
	case b.report.Failed != 0:
		return b.report, ErrThreshold
	default:
		return b.report, nil
	}
}

func (b *batch) bind(ctx context.Context) error {
	ctx, cancel := context.WithDeadline(ctx, b.start)
	defer cancel()
	logins := make([]workload.Login, 0, len(b.workers))
	for range b.workers {
		select {
		case <-ctx.Done():
			return ErrSetup
		case l := <-b.ready:
			logins = append(logins, l)
		}
	}
	parts := make([][]workload.Login, b.cfg.Parts)
	parts[b.cfg.Index] = logins
	if b.cfg.Parts == 2 {
		local := Ready{Identity: b.report.Meter.Identity, LoginOrigin: b.cfg.LoginAt.UnixNano(), Fixtures: b.fixtures, Logins: slices.Clone(logins)}
		peer, err := b.hooks.Join(ctx, local)
		if err != nil || !b.peer(peer.Identity) || peer.LoginOrigin != local.LoginOrigin || peer.Fixtures != local.Fixtures {
			return ErrSetup
		}
		parts[1-b.cfg.Index] = peer.Logins
	}
	for _, part := range parts {
		for _, l := range part {
			if b.owners[l.UID] {
				return ErrIdentity
			}
		}
	}
	roster, err := b.plan.Bind(parts...)
	if err != nil {
		return ErrIdentity
	}
	if b.hooks.Ready != nil {
		if err := b.observeReady(ctx); err != nil {
			return err
		}
	}
	if ctx.Err() != nil || !b.Now().Before(b.start) {
		return ErrSetup
	}
	b.roster = roster
	close(b.bound)
	return nil
}

func (b *batch) peer(id windows.Identity) bool {
	want := b.report.Meter.Identity
	want.Driver = driver(1 - b.cfg.Index)
	return id == want
}

func (b *batch) coordinate(ctx context.Context) error {
	if err := b.bind(ctx); err != nil {
		if ctx.Err() == nil {
			b.report.Failure = &Point{Stage: "bind", Window: -2}
		}
		return err
	}
	for i := range b.cfg.Windows {
		for _, w := range b.workers {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case idx := <-w.done:
				if idx != i {
					return windows.ErrEvidence
				}
			}
		}
		if err := b.Wait(ctx, b.start.Add(Warmup+time.Duration(i+1)*windows.Width)); err != nil {
			return err
		}
		raw, err := b.stream.Seal(i, b.expected)
		if err != nil {
			b.report.Failure = &Point{Stage: "seal", Window: i}
			return windows.ErrEvidence
		}
		if i == 0 {
			bySlot := map[int64]int{}
			for j, u := range raw.Users {
				bySlot[u.UID] = j
			}
			for _, worker := range b.workers {
				u := &raw.Users[bySlot[worker.reader.Slot]]
				u.WarmBeat = worker.warmBeat
				u.WarmOK = int(worker.warm.OK) - worker.warmBeat
				u.WarmMissedBusy = int(worker.warm.MissedBusy)
				u.WarmMissedLate = int(worker.warm.MissedLate)
			}
		}
		b.report.Sealed++
		if err := b.publish(ctx, raw); err != nil {
			if ctx.Err() == nil {
				b.report.Failure = &Point{Stage: "publish", Window: i}
			}
			return err
		}
	}
	return nil
}

func coverage(w windows.Window) []workload.Coverage {
	rows := make([]workload.Coverage, len(w.Users))
	for i, u := range w.Users {
		rows[i] = workload.Coverage(u)
	}
	return rows
}

func (b *batch) publish(ctx context.Context, w windows.Window) error {
	// A blocked sink must not retain an unbounded series of frames.
	ctx, cancel := context.WithDeadline(ctx, b.start.Add(w.Start+2*windows.Width))
	defer cancel()
	parts := make([][]workload.Coverage, b.cfg.Parts)
	parts[b.cfg.Index] = coverage(w)
	if !w.ValidVisitors() {
		return windows.ErrEvidence
	}
	peer, err := b.deliver(ctx, w, parts)
	if err != nil && b.hooks.Observed != nil {
		return err
	}
	if err != nil || ctx.Err() != nil {
		return ErrOutput
	}
	if b.cfg.Parts == 2 {
		if peer == nil || !b.peer(peer.Identity) || peer.Index != w.Index || peer.Start != w.Start {
			return windows.ErrEvidence
		}
		parts[1-b.cfg.Index] = coverage(*peer)
		if !peer.ValidVisitors() {
			return windows.ErrEvidence
		}
	} else if peer != nil {
		return windows.ErrEvidence
	}
	combined := windows.Combined(w, peer)
	if !combined.WarmPassed() {
		return windows.ErrEvidence
	}
	if !combined.Passed() {
		b.report.Failed++
	}
	if b.hooks.Observed == nil && b.roster.CheckWindow(w.Start, parts...) != nil {
		return windows.ErrEvidence
	}
	return nil
}
