package generator

import (
	"context"
	"errors"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
	"google.golang.org/protobuf/proto"
)

// One goroutine owns the connection through login, warmup and measurement.
// Local counters survive early cancellation even when a frame cannot seal.
type worker struct {
	*batch
	reader                 workload.Reader
	done                   chan int
	s                      session
	uid                    int64
	targets                []int64
	boundSession           Binding
	loginOK, closed        bool
	warmBeat               int
	tail, tailOK           bool
	setupBeats             int
	warm, measured         Counts
	lastEnd                time.Duration
	point                  Point
	failure, refusal, miss *Point
}

func (w *worker) run(ctx context.Context, stop context.CancelCauseFunc) {
	planned := int64(w.reader.Planned())
	w.warm.Planned = planned * int64(Warmup/windows.Width)
	w.measured.Planned = planned * int64(w.cfg.Windows)
	w.point = Point{Stage: "login", Slot: w.reader.Slot, Window: -2, Due: w.reader.LoginAt}
	if err := w.execute(ctx); err != nil && ctx.Err() == nil {
		w.failure = &w.point
		stop(err)
	}
	if w.s != nil {
		w.closed = w.s.Close() == nil
		if !w.closed && ctx.Err() == nil {
			w.failure = &Point{Stage: "close", Slot: w.reader.Slot, Window: w.point.Window}
			stop(ErrClose)
		}
	}
}

func (w *worker) execute(ctx context.Context) error {
	if err := w.connect(ctx); err != nil {
		return err
	}
	if w.hooks.Ready != nil {
		w.targets = make([]int64, w.cfg.Windows+1)
	}
	w.ready <- workload.Login{Slot: w.reader.Slot, UID: w.uid}
	if err := w.keepAlive(ctx); err != nil {
		return err
	}
	select {
	case <-w.bound:
	case <-ctx.Done():
		return ctx.Err()
	default:
		return ErrSetup
	}
	if r, ok := w.roster.Lookup(w.s.UID()); !ok || r != w.reader {
		return ErrIdentity
	}
	for i := -int(Warmup / windows.Width); i < w.cfg.Windows; i++ {
		start := Warmup + time.Duration(i)*windows.Width
		if i == 0 && (w.warmBeat != 24 || w.warm.OK <= 24 && w.reader.Kind != workload.Idle || w.warm.Busy+w.warm.Full != 0) {
			w.point = Point{Slot: w.reader.Slot, Stage: "warmup", Window: -1, Outcome: "unconfirmed"}
			return windows.ErrEvidence
		}
		w.point.Window = max(i, -1)
		if err := w.window(ctx, start); err != nil {
			return err
		}
		if w.targets != nil {
			if row, ok := w.binding(); !ok || row != w.boundSession {
				return ErrIdentity
			}
		}
		if i >= 0 {
			select {
			case w.done <- i:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	due := Warmup + time.Duration(w.cfg.Windows)*windows.Width + w.reader.BeatPhase
	if err := w.Wait(ctx, w.start.Add(due)); err != nil {
		return err
	}
	w.point = Point{Stage: "tail", Window: w.cfg.Windows, Slot: w.reader.Slot, ID: w.point.ID + 1, Group: string(w.reader.Protocol) + "/heartbeat", Due: due, Sent: w.Now().Sub(w.start)}
	w.tail = true
	call, cancel := context.WithDeadline(ctx, w.start.Add(due+time.Second))
	defer cancel()
	err := client.ErrMismatch
	if w.s.UID() == w.uid {
		err = w.s.Heartbeat(call)
		if w.s.UID() != w.uid {
			err = client.ErrMismatch
		}
	}
	w.point.End = w.Now().Sub(w.start)
	w.point.Outcome, err = outcome(err, w.point.End-due, workload.Heartbeat)
	w.point.Late = errors.Is(err, ErrLate)
	w.tailOK = err == nil
	return err
}

func (w *worker) connect(ctx context.Context) error {
	due := w.login.Add(w.reader.LoginAt)
	if err := w.Wait(ctx, due); err != nil {
		return err
	}
	w.point.Sent = w.Now().Sub(w.login)
	if w.point.Sent-w.reader.LoginAt >= workload.LoginInterval {
		return ErrLogin
	}
	ctx, cancel := context.WithDeadline(ctx, w.start)
	defer cancel()
	s, uid, err := w.open(ctx, w.reader)
	w.s = s
	if errors.Is(err, errGate) {
		w.point.Stage = "gate"
		return ErrLogin
	}
	if err != nil || s == nil {
		return ErrLogin
	}
	if uid <= 0 || uid != s.UID() || w.owners[uid] {
		return ErrIdentity
	}
	w.uid = uid
	w.point.Stage = "player-login"
	if err = s.Login(ctx, false); err != nil {
		if errors.Is(err, client.ErrMismatch) {
			return ErrIdentity
		}
		return ErrLogin
	}
	w.point.End = w.Now().Sub(w.login)
	if s.UID() != uid {
		return ErrIdentity
	}
	w.loginOK = true
	return nil
}

// The earliest logins can precede warmup by minutes. Extend the same
// five-second phase backwards through the remaining login ramp.
func (w *worker) keepAlive(ctx context.Context) error {
	now := w.Now()
	if !now.Before(w.start) {
		return ErrSetup
	}
	first := w.start.Add(w.reader.BeatPhase)
	for due := now.Add(first.Sub(now) % workload.BeatPeriod); due.Before(w.start); due = due.Add(workload.BeatPeriod) {
		if err := w.Wait(ctx, due); err != nil {
			return err
		}
		w.point = Point{Stage: "setup-heartbeat", Slot: w.reader.Slot, Window: -2, Due: due.Sub(w.start), Sent: w.Now().Sub(w.start)}
		if w.s.UID() != w.uid {
			return ErrIdentity
		}
		if w.point.Sent-w.point.Due >= time.Second {
			return context.DeadlineExceeded
		}
		call, cancel := context.WithDeadline(ctx, due.Add(time.Second))
		err := w.s.Heartbeat(call)
		cancel()
		w.lastEnd = w.Now().Sub(w.start)
		w.point.End = w.lastEnd
		if err != nil || w.lastEnd-w.point.Due >= time.Second {
			return ErrUnknown
		}
		w.setupBeats++
	}
	return w.Wait(ctx, w.start)
}

// One tick of lookahead prevents a stalled scheduler from firing a backlog.
func (w *worker) window(ctx context.Context, start time.Duration) error {
	events, err := w.events(w.reader, start)
	if err != nil || events == nil {
		return windows.ErrEvidence
	}
	var pending workload.Event
	count := 0
	for e := range events {
		if e.Due < start || e.Due >= start+windows.Width || count != 0 && e.Due <= pending.Due {
			return windows.ErrEvidence
		}
		if count > 0 {
			if err := w.tick(ctx, pending, e.Due); err != nil {
				return err
			}
		}
		pending = e
		count++
	}
	if count != w.reader.Planned() {
		return windows.ErrEvidence
	}
	next := w.reader.BeatPhase
	if w.reader.DetailPeriod != 0 {
		next = min(next, w.reader.DetailPhase)
	}
	return w.tick(ctx, pending, start+windows.Width+next)
}

func (w *worker) tick(ctx context.Context, e workload.Event, next time.Duration) error {
	if err := w.Wait(ctx, w.start.Add(e.Due)); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p := Point{Stage: "exchange", Slot: w.reader.Slot, ID: w.point.ID + 1, Group: e.Group, Due: e.Due, Window: w.point.Window}
	w.point = p
	ticket, err := w.stream.Begin(p.Slot, meter.Slot{ID: p.ID, Due: p.Due, Group: p.Group})
	if err != nil {
		return err
	}
	now := w.Now().Sub(w.start)
	var fatal error
	late := false
	switch {
	case p.Due < w.lastEnd:
		p.Outcome, p.End = "missed_busy", now
	case now >= next || now-p.Due >= time.Second:
		p.Outcome, p.End = "missed_late", now
	default:
		p.Sent = now
		call, cancel := context.WithDeadline(ctx, w.start.Add(p.Due+time.Second))
		err = w.measure(call, e)
		p.End = w.Now().Sub(w.start)
		cancel()
		w.lastEnd = p.End
		p.Outcome, fatal = outcome(err, p.End-p.Due, e.Op)
		late = errors.Is(fatal, ErrLate)
		p.Late = late
	}
	w.point = p
	if p.Window < 0 && p.Outcome == "ok" {
		if e.Op == workload.Heartbeat {
			w.warmBeat++
		}
	}
	w.count(p, late)
	if err = ticket.Record(meter.Event{ID: p.ID, Sent: p.Sent, End: p.End, Outcome: p.Outcome}); err != nil {
		return err
	}
	if late {
		if _, err = ticket.Late(p.End); err != nil {
			return windows.ErrEvidence
		}
	}
	return fatal
}

func (w *worker) measure(ctx context.Context, e workload.Event) error {
	if w.s.UID() != w.uid {
		return client.ErrMismatch
	}
	var err error
	switch e.Op {
	case workload.Heartbeat:
		if e.RoomID != 0 {
			return client.ErrMismatch
		}
		err = w.s.MeasuredHeartbeat(ctx)
	case workload.Detail:
		want := w.views[e.RoomID]
		if e.RoomID != w.reader.RoomID || want == nil {
			return client.ErrMismatch
		}
		out := new(msg.SCRoomDetail)
		err = w.s.MeasuredRoomDetail(ctx, e.RoomID, out)
		if w.targets != nil {
			w.targets[w.point.Window+1] = e.RoomID
		}
		// Exact visitor projection also forbids members, invitations and requests.
		if err == nil && !proto.Equal(want, out) {
			return client.ErrMismatch
		}
	default:
		return client.ErrMismatch
	}
	if w.s.UID() != w.uid {
		return client.ErrMismatch
	}
	return err
}

func outcome(err error, elapsed time.Duration, op workload.Operation) (string, error) {
	switch {
	case errors.Is(err, client.ErrDuplicate):
		return "duplicate", ErrIdentity
	case errors.Is(err, client.ErrMismatch):
		return "mismatch", ErrIdentity
	case err == nil && elapsed <= time.Second:
		return "ok", nil
	case err == nil:
		return "timeout", ErrLate
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", context.DeadlineExceeded
	case errors.Is(err, client.ErrTransport):
		return "disconnect", windows.ErrDisconnect
	case elapsed > time.Second && errors.Is(err, client.ErrRejected):
		return "timeout", ErrLate
	case op == workload.Detail && errors.Is(err, client.ErrRoomReadBusy):
		return "busy", nil
	case op == workload.Detail && (errors.Is(err, client.ErrRoomCommandWindowFull) || errors.Is(err, client.ErrRoomReadWindowFull)):
		return "full", nil
	default:
		return "error", ErrUnknown
	}
}

func (w *worker) count(p Point, late bool) {
	c := &w.measured
	if p.Window < 0 {
		c = &w.warm
	}
	switch p.Outcome {
	case "ok":
		c.OK++
	case "busy":
		c.Busy++
	case "full":
		c.Full++
	case "missed_busy":
		c.MissedBusy++
	case "missed_late":
		c.MissedLate++
	case "timeout":
		c.Timeout++
		if late {
			c.Late++
		}
	default:
		c.Errors++
	}
	if (p.Outcome == "busy" || p.Outcome == "full") && w.refusal == nil {
		w.refusal = &p
	}
	if (p.Outcome == "missed_busy" || p.Outcome == "missed_late") && w.miss == nil {
		w.miss = &p
	}
}

func (c *Counts) add(v Counts) {
	c.Planned += v.Planned
	c.OK += v.OK
	c.Busy += v.Busy
	c.Full += v.Full
	c.Timeout += v.Timeout
	c.Late += v.Late
	c.Errors += v.Errors
	c.MissedBusy += v.MissedBusy
	c.MissedLate += v.MissedLate
}

func earlier(a, b *Point) *Point {
	if a == nil || b != nil && b.Due < a.Due {
		return b
	}
	return a
}

func (r *Report) collect(w *worker) {
	if w.tail {
		r.Tail++
	}
	if w.tailOK {
		r.TailOK++
	}
	if w.loginOK {
		r.LoggedIn++
	}
	if w.closed {
		r.Closed++
	}
	r.SetupBeats += w.setupBeats
	r.Warm.add(w.warm)
	r.Measured.add(w.measured)
	r.Failure = earlier(r.Failure, w.failure)
	r.FirstRefusal = earlier(r.FirstRefusal, w.refusal)
	r.FirstMiss = earlier(r.FirstMiss, w.miss)
}
