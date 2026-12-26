package loadcmd

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

type settings struct {
	Plan    workload.Config `json:"plan"`
	Batch   string          `json:"batch"`
	Rooms   []fixture       `json:"rooms"`
	Login   int64           `json:"login"`
	Origin  int64           `json:"origin"`
	Parts   int             `json:"parts"`
	Windows int             `json:"windows"`
}

type driver struct {
	*job
	cfg            generator.Config
	plan           *workload.Plan
	owners         map[int64]bool
	slots          [2][]int64
	perSlot        []int
	groups         [2]map[string]int
	identity       windows.Identity
	planned        int64
	joined         bool
	bindings       []generator.Binding
	readySum       string
	next, failed   int
	warm, measured generator.Counts
}

func (j *job) configure(s settings) (*driver, error) {
	if j.V == 3 && (s.Parts != 1 || s.Windows != 10 || j.Driver != 0) {
		return nil, errProtocol
	}
	plan, err := j.newPlan(s.Plan)
	if err != nil {
		return nil, err
	}
	c := generator.Config{Plan: s.Plan, ServerID: 1, Index: j.Driver, Parts: s.Parts, Windows: s.Windows,
		LoginAt: time.Unix(0, s.Login), Origin: time.Unix(0, s.Origin), Rooms: map[int64]generator.Fixture{}}
	if _, err = hex.Decode(c.RunID[:], []byte(j.Run)); err != nil {
		return nil, errProtocol
	}
	all, err := plan.Part(0, 1)
	now := time.Now()
	if err != nil || c.Index >= c.Parts || c.Parts < 1 || c.Parts > 2 || c.Windows < generator.MinWindows ||
		c.Windows > int(24*time.Hour/windows.Width) || !c.LoginAt.After(now) || c.Origin.After(now.Add(24*time.Hour)) ||
		!c.Origin.After(c.LoginAt.Add(all[len(all)-1].LoginAt)) {
		return nil, errProtocol
	}
	rooms := plan.Rooms()
	if len(rooms) != len(s.Rooms) || s.Batch == "" || s.Batch != batchID(j.Run, s.Plan, s.Rooms) {
		return nil, errProtocol
	}
	d := &driver{job: j, plan: plan, owners: make(map[int64]bool), perSlot: make([]int, len(all)+1)}
	for i, f := range s.Rooms {
		if !f.valid(rooms[i].ID) || d.owners[f.Owner] || f.Created > c.LoginAt.Unix() {
			return nil, errProtocol
		}
		d.owners[f.Owner] = true
		c.Rooms[f.Room] = generator.Fixture{Type: f.Type, Owner: f.Owner, CreatedAt: f.Created}
	}
	for i := range c.Parts {
		readers, err := plan.Part(i, c.Parts)
		if err != nil {
			return nil, errProtocol
		}
		d.partition(i, readers)
	}
	d.cfg = c
	d.identity = windows.Identity{Run: j.Run, Driver: "load-" + strconv.Itoa(j.Driver), Origin: s.Origin, Warmup: generator.Warmup,
		Windows: s.Windows, Burst: s.Plan.Profile == workload.HBurst}
	return d, nil
}

func (d *driver) partition(index int, readers []workload.Reader) {
	const beats = int(workload.Width / workload.BeatPeriod)
	d.groups[index] = make(map[string]int)
	for _, r := range readers {
		d.slots[index] = append(d.slots[index], r.Slot)
		d.perSlot[r.Slot] = r.Planned()
		d.groups[index][string(r.Protocol)+"/heartbeat"] += beats
		if r.Planned() > beats {
			d.groups[index][string(r.Protocol)+"/detail/"+string(r.Kind)] += r.Planned() - beats
		}
		if index == d.Driver {
			d.planned += int64(r.Planned())
		}
	}
	slices.Sort(d.slots[index])
}

func (j *job) generate(ctx context.Context) error {
	j.Stage = "load"
	s, err := initial[settings](ctx, j, "load")
	if err != nil {
		return err
	}
	d, err := j.configure(s)
	if err != nil {
		return err
	}
	j.Rooms = len(s.Rooms)
	keys, err := j.credentials(ctx)
	if err != nil {
		return err
	}
	j.Stage = "run"
	h := generator.Hooks{Publish: d.publish}
	if j.V == 3 {
		h = generator.Hooks{Ready: d.ready, Observed: d.publishObserved}
	}
	if s.Parts == 2 {
		h.Join = d.join
	}
	r, err := j.load(ctx, d.cfg, keys, h)
	j.Tail, j.TailOK = r.Tail, r.TailOK
	j.Failure = d.diagnostic(r.Failure)
	j.Logged, j.Closed, j.SetupBeats = r.LoggedIn, r.Closed, r.SetupBeats
	j.Sealed, j.Failed, j.Warm, j.Measured = r.Sealed, r.Failed, r.Warm, r.Measured
	if err != nil && !errors.Is(err, generator.ErrThreshold) {
		return err
	}
	j.Stage = "verify"
	if !d.complete(r) || (r.Failed > 0) != (err != nil) {
		return errProtocol
	}
	if finishErr := j.finish(ctx, s.Batch, s.Rooms); finishErr != nil {
		return errors.Join(err, finishErr)
	}
	if err != nil {
		j.Stage = "threshold"
	}
	return err
}

func (d *driver) complete(r generator.Report) bool {
	slots := d.slots[d.Driver]
	return d.next == d.cfg.Windows && r.Sealed == d.next && r.Failed == d.failed && r.Failure == nil &&
		r.Meter.Identity == d.identity && slices.Equal(slices.Sorted(slices.Values(r.Meter.UIDs)), slots) &&
		r.Tail == len(slots) && r.TailOK == r.Tail && r.Warm == d.warm && r.LoggedIn == len(slots) && r.Closed == r.LoggedIn && r.SetupBeats >= 0 &&
		r.Warm.Planned == d.planned*int64(generator.Warmup/windows.Width) && conserved(r.Warm) &&
		r.Measured == d.measured && r.Measured.Planned == d.planned*int64(d.next)
}

func conserved(c generator.Counts) bool {
	remaining := c.Planned
	for _, n := range []int64{c.OK, c.Busy, c.Full, c.Errors, c.MissedBusy, c.MissedLate, c.Timeout} {
		if n < 0 || n > remaining {
			return false
		}
		remaining -= n
	}
	return remaining == 0 && c.Late >= 0 && c.Late <= c.Timeout
}

// The generator supplies its own plan digest. Pin it at the first local
// callback, before admitting any peer values, and retain it through close.
func (d *driver) local(id windows.Identity) bool {
	if d.identity.Plan == "" {
		b, err := hex.DecodeString(id.Plan)
		if err != nil || len(b) != 32 || hex.EncodeToString(b) != id.Plan {
			return false
		}
		d.identity.Plan = id.Plan
	}
	return id == d.identity
}

func (d *driver) peer() windows.Identity {
	id := d.identity
	id.Driver = "load-" + strconv.Itoa(1-d.Driver)
	return id
}

type login struct {
	Slot int64 `json:"slot"`
	UID  int64 `json:"uid"`
}

type ready struct {
	Identity windows.Identity `json:"identity"`
	Login    int64            `json:"login"`
	Fixtures string           `json:"fixtures"`
	Logins   []login          `json:"logins"`
}

func (d *driver) join(ctx context.Context, local generator.Ready) (generator.Ready, error) {
	d.Stage = "join"
	var peer generator.Ready
	if d.joined || !d.local(local.Identity) || local.LoginOrigin != d.cfg.LoginAt.UnixNano() || len(local.Logins) != len(d.slots[d.Driver]) {
		return peer, d.invalid()
	}
	q := ready{Identity: local.Identity, Login: local.LoginOrigin, Fixtures: hex.EncodeToString(local.Fixtures[:]), Logins: make([]login, len(local.Logins))}
	for i, l := range local.Logins {
		if d.owners[l.UID] || l.UID <= 0 {
			return peer, d.invalid()
		}
		q.Logins[i] = login{Slot: l.Slot, UID: l.UID}
	}
	a, err := exchange[ready](ctx, d.pipe, "join", q)
	if err != nil {
		return peer, err
	}
	if a.Identity != d.peer() || a.Login != q.Login || a.Fixtures != q.Fixtures || len(a.Logins) != len(d.slots[1-d.Driver]) {
		return peer, d.invalid()
	}
	peer = generator.Ready{Identity: a.Identity, LoginOrigin: a.Login, Fixtures: local.Fixtures, Logins: make([]workload.Login, len(a.Logins))}
	for i, l := range a.Logins {
		if d.owners[l.UID] {
			return generator.Ready{}, d.invalid()
		}
		peer.Logins[i] = workload.Login{Slot: l.Slot, UID: l.UID}
	}
	var parts [2][]workload.Login
	parts[d.Driver], parts[1-d.Driver] = local.Logins, peer.Logins
	if _, err = d.plan.Bind(parts[:]...); err != nil {
		return generator.Ready{}, d.invalid()
	}
	d.joined = true
	d.Stage = "run"
	return peer, nil
}

func (j *job) invalid() error {
	j.stop(errProtocol)
	return errProtocol
}

func (d *driver) diagnostic(p *generator.Point) *generator.Point {
	if p == nil || !slices.Contains(d.slots[d.Driver], p.Slot) || d.groups[d.Driver][p.Group] == 0 || p.ID <= 0 || p.Window < -1 || p.Window > d.cfg.Windows || p.Due < 0 || p.Sent < p.Due || p.End < p.Sent {
		return nil
	}
	if p.Stage != "exchange" && p.Stage != "tail" {
		return nil
	}
	switch p.Outcome {
	case "timeout", "error", "disconnect", "duplicate", "mismatch":
		return p
	default:
		return nil
	}
}
