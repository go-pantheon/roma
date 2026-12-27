package main

import (
	"context"
	"errors"
	"hash/fnv"
	"strconv"
	"time"

	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"google.golang.org/protobuf/proto"
)

type player interface {
	UID() int64
	Heartbeat(context.Context) error
	Room(context.Context, int64, seq.RoomSeq, proto.Message, proto.Message) error
}

type report struct {
	Result                                         string
	Stage                                          string
	Planned, OK, Rejected, Errors, Timeout, Unsent int
	Heartbeats                                     [2]int
	Pushes                                         [2]uint64
	Confirmed                                      int
	WaitMS, ElapsedMS                              int64
	Disconnected                                   bool
}

func (r *report) plan(n int) {
	r.Planned += n
	r.Unsent += n
}

func (r *report) request(ctx context.Context, stage string, due, cutoff time.Time, send func(context.Context) error) error {
	r.Stage = stage
	end := due.Add(time.Second)
	if !cutoff.IsZero() && cutoff.Before(end) {
		end = cutoff
	}
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(end) {
		return context.DeadlineExceeded
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.Unsent--
	err := send(ctx)
	if !time.Now().Before(end) {
		err = context.DeadlineExceeded
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		r.Timeout++
	case errors.Is(err, client.ErrRejected):
		r.Rejected++
	case err != nil:
		r.Errors++
	default:
		r.OK++
	}
	return err
}

type checkpoint func(int) (<-chan int, error)

type smoke struct {
	players                       [2]player
	report                        *report
	due                           [2]time.Time
	flowEnd                       time.Time
	roomID, kind, created, joined int64
}

const period = 5 * time.Second

func offset(uid int64) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write(strconv.AppendInt(nil, uid, 10))
	return time.Duration(h.Sum64() % uint64(period))
}

func exercise(ctx context.Context, players [2]player, id, kind int64, confirm checkpoint, r *report) error {
	if players[0].UID() <= 0 || players[1].UID() <= 0 || players[0].UID() == players[1].UID() || id <= 0 || kind <= 0 {
		return client.ErrMismatch
	}
	s := smoke{players: players, roomID: id, kind: kind, report: r}
	r.plan(4 + 5 + 10 + 2) // Two beats per player, writes, both views, and lists.
	start := time.Now()
	for i, p := range players {
		s.due[i] = start.Add(offset(p.UID()))
	}
	delta := s.due[0].Sub(s.due[1]).Abs()
	if delta < 100*time.Millisecond || period-delta < 100*time.Millisecond {
		s.due[1] = start.Add((offset(players[1].UID()) + period/2) % period)
	}
	for r.Heartbeats[0] < 2 || r.Heartbeats[1] < 2 {
		if err := s.wait(ctx, nil, 0); err != nil {
			return err
		}
	}
	for version := 1; version <= 5; version++ {
		if version == 2 {
			s.flowEnd = time.Now().Add(2 * time.Second)
		}
		if err := s.change(ctx, version); err != nil {
			return err
		}
		for i := range players {
			if err := s.detail(ctx, i, version); err != nil {
				return err
			}
		}
		if version == 4 {
			s.flowEnd = time.Time{}
		}
		if err := s.confirm(ctx, confirm, version); err != nil {
			return err
		}
		if version == 1 || version == 5 {
			if err := s.list(ctx, version == 1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *smoke) nextBeat() int {
	if s.due[1].Before(s.due[0]) {
		return 1
	}
	return 0
}

func (s *smoke) beat(ctx context.Context, i int, cutoff time.Time) error {
	r := s.report
	if r.Heartbeats[i] >= 2 {
		r.plan(1)
	}
	if err := r.request(ctx, []string{"A.heartbeat", "B.heartbeat"}[i], s.due[i], cutoff, s.players[i].Heartbeat); err != nil {
		return err
	}
	r.Heartbeats[i]++
	s.due[i] = s.due[i].Add(period)
	return nil
}

func waitDone(ctx context.Context, deadline time.Time, hasDeadline bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if hasDeadline && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// One event loop services both schedules even when the external witness is slow.
func (s *smoke) wait(ctx context.Context, ack <-chan int, version int) error {
	deadline, hasDeadline := ctx.Deadline()
	for {
		if err := waitDone(ctx, deadline, hasDeadline); err != nil {
			return err
		}
		i := s.nextBeat()
		var timer *time.Timer
		var beat <-chan time.Time
		if !hasDeadline || s.due[i].Before(deadline) {
			timer = time.NewTimer(time.Until(s.due[i]))
			beat = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return ctx.Err()
		case v, ok := <-ack:
			if timer != nil {
				timer.Stop()
			}
			if !ok {
				return client.ErrTransport
			}
			if v != version {
				return client.ErrMismatch
			}
			return waitDone(ctx, deadline, hasDeadline)
		case <-beat:
			if err := waitDone(ctx, deadline, hasDeadline); err != nil {
				return err
			}
			if err := s.beat(ctx, i, time.Time{}); err != nil {
				return err
			}
			if ack == nil {
				return nil
			}
			s.report.Stage = "checkpoint"
		}
	}
}

func (s *smoke) confirm(ctx context.Context, confirm checkpoint, v int) error {
	s.report.Stage = "checkpoint"
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ack, err := confirm(v)
	if err == nil && ack == nil {
		err = client.ErrTransport
	}
	if err == nil {
		err = s.wait(ctx, ack, v)
	}
	wait := time.Since(start)
	s.report.WaitMS += wait.Milliseconds()
	if err != nil {
		return err
	}
	if !s.flowEnd.IsZero() {
		s.flowEnd = s.flowEnd.Add(wait)
	}
	s.report.Confirmed = v
	return nil
}
