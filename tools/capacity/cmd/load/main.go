// Command load runs a bounded visitor workload against the local test gates.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/capacity/wire"
)

type fixture struct {
	TCP, WS string
	Created int64
	Tokens  []string
	Profile string
	Times   []int64
}

type options struct {
	seconds, hz, window int
	burst               bool
}

func (f fixture) valid(opts options, mode, profile, clients string) bool {
	n := len(f.Tokens)
	if mode != "real" {
		return (mode == "" || mode == "memory") && f.Profile == "" && len(f.Times) == 0 && f.Created > 0 && n >= 2 && n <= 128 && n%2 == 0
	}
	rooms := 16
	if profile == "hot" {
		rooms = 2
		n -= 2
	} else if profile != "spread" {
		return false
	}
	for _, created := range f.Times {
		if created <= 0 {
			return false
		}
	}
	return f.Profile == profile && len(f.Times) == rooms && n >= 2 && n <= 128 && n%2 == 0 &&
		clients == strconv.Itoa(n) && opts.window == 5 && !opts.burst
}

func (f fixture) target(i int) (room, created int64) {
	if f.Profile == "" {
		return 72, f.Created
	}
	key := i % 16
	if f.Profile == "hot" {
		key = i / (len(f.Tokens) - 2)
	}
	return 72 + 2*int64(key), f.Times[key]
}

func (f fixture) duration(opts options) int {
	if f.Profile == "hot" {
		return max(35, opts.seconds+5) + 10
	}
	return opts.seconds
}

func schedule(index, count, seconds, hz int, burst bool) []meter.Slot {
	return segment(index, count, seconds, hz, burst, "hot", 0, 0)
}

func segment(index, count, seconds, hz int, burst bool, phase string, start, offset int) []meter.Slot {
	group := "tcp/detail/" + phase
	if index%2 != 0 {
		group = "ws/detail/" + phase
	}
	slots := make([]meter.Slot, seconds*hz)
	skew := index
	if burst {
		skew = 0
	}
	for i := range slots {
		slots[i] = meter.Slot{ID: int64(offset + i*count + index + 1), Group: group,
			Due: time.Duration(start)*time.Second + time.Second*time.Duration(i*count+skew)/time.Duration(hz*count)}
	}
	return slots
}

// Main IDs cycle through N visitors across phases. The two cold visitors
// alternate after N*(seconds*hz + total-seconds) main IDs.
func (f fixture) plan(i int, opts options) []meter.Slot {
	n := len(f.Tokens)
	switch f.Profile {
	case "":
		return schedule(i, n, opts.seconds, opts.hz, opts.burst)
	case "spread":
		return segment(i, n, opts.seconds, opts.hz, false, "spread", 0, 0)
	}
	n -= 2
	total := f.duration(opts)
	if i >= n {
		return segment(i-n, 2, total, 5, false, "cold", 0, n*(opts.seconds*opts.hz+total-opts.seconds))
	}
	slots := schedule(i, n, opts.seconds, opts.hz, false)
	recovery := total - 10
	slots = append(slots, segment(i, n, recovery-opts.seconds, 1, false, "transition", opts.seconds, n*len(slots))...)
	return append(slots, segment(i, n, 10, 1, false, "recovery", recovery, n*len(slots))...)
}

// A slow connection only delays its own reader. Never send a backlog after a stall.
func drive(start time.Time, slots []meter.Slot, period time.Duration, detail func(time.Time) error) []meter.Event {
	events := make([]meter.Event, 0, len(slots))
	var busyUntil time.Duration
	for _, slot := range slots {
		switch {
		case strings.HasSuffix(slot.Group, "/cold"):
			period = time.Second / 5
		case strings.HasSuffix(slot.Group, "/transition"), strings.HasSuffix(slot.Group, "/recovery"):
			period = time.Second
		}
		due := start.Add(slot.Due)
		time.Sleep(time.Until(due))
		now := time.Since(start)
		event := meter.Event{ID: slot.ID, End: now}
		switch {
		case busyUntil > slot.Due:
			event.Outcome = "missed_busy"
		case now-slot.Due >= period:
			event.Outcome = "missed_late"
		default:
			event.Sent = now
			err := detail(due.Add(time.Second))
			event.End = time.Since(start)
			busyUntil = event.End
			event.Outcome = "ok"
			if errors.Is(err, wire.ErrWindowFull) {
				event.Outcome = "rejected"
			} else if err != nil {
				event.Outcome = "error"
				if event.End-slot.Due >= time.Second {
					event.Outcome = "timeout"
				}
			}
			if event.Outcome == "error" || event.Outcome == "timeout" || event.End-slot.Due > time.Second {
				return append(events, event)
			}
		}
		events = append(events, event)
	}
	return events
}

type result struct {
	Plan    []meter.Slot   `json:"plan,omitempty"`
	Reports []meter.Report `json:"reports"`
	Events  []meter.Event  `json:"events"`
	Passed  bool           `json:"passed"`
}

func measure(clients []*wire.Client, f fixture, opts options) (result, error) {
	count := len(clients)
	plans := make([][]meter.Slot, count)
	observations := make([][]meter.Event, count)
	for i := range clients {
		plans[i] = f.plan(i, opts)
	}
	start := time.Now().Add(100 * time.Millisecond)
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			room, created := f.target(i)
			observations[i] = drive(start, plans[i], time.Second/time.Duration(opts.hz), func(deadline time.Time) error {
				return c.Detail(deadline, room, 17, created)
			})
		})
	}
	wg.Wait()
	time.Sleep(time.Until(start.Add(time.Duration(f.duration(opts)) * time.Second)))
	size := 0
	for _, slots := range plans {
		size += len(slots)
	}
	plan := make([]meter.Slot, 0, size)
	events := make([]meter.Event, 0, size)
	for i := range clients {
		plan = append(plan, plans[i]...)
		events = append(events, observations[i]...)
	}
	return evaluate(plan, events, opts.window, f.Profile != "")
}

func evaluate(plan []meter.Slot, events []meter.Event, window int, includePlan bool) (result, error) {
	reports, err := meter.Evaluate(plan, events, time.Duration(window)*time.Second)
	passed := err == nil
	for i := range reports {
		r := &reports[i]
		if strings.HasSuffix(r.Group, "/cold") || strings.HasSuffix(r.Group, "/recovery") || strings.HasSuffix(r.Group, "/transition") {
			r.Passed = r.Passed && r.OK == r.Planned
		}
		passed = passed && r.Passed
	}
	if !includePlan {
		plan = nil
	}
	return result{Plan: plan, Reports: reports, Events: events, Passed: passed}, err
}

func run(input io.Reader, output io.Writer, opts options) (err error) {
	var f fixture
	if json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&f) != nil ||
		!f.valid(opts, os.Getenv("PAIR_MODE"), os.Getenv("CAPACITY_PROFILE"), os.Getenv("CAPACITY_CLIENTS")) {
		return errors.New("invalid local fixture")
	}
	if opts.seconds < 1 || opts.seconds > 120 || opts.hz < 1 || opts.hz > 25 || opts.window < 1 || opts.window > 30 {
		return errors.New("invalid load plan")
	}
	clients := make([]*wire.Client, 0, len(f.Tokens))
	defer func() {
		for _, c := range clients {
			err = errors.Join(err, c.Close())
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for i, token := range f.Tokens {
		web := i%2 == 1
		addr := f.TCP
		if web {
			addr = f.WS
		}
		c, dialErr := wire.Dial(ctx, addr, web, 1000+int64(i), token)
		if dialErr != nil {
			return fmt.Errorf("login %d: %w", i, dialErr)
		}
		clients = append(clients, c)
		room, created := f.target(i)
		if err = c.Detail(time.Now().Add(time.Second), room, 17, created); err != nil {
			return fmt.Errorf("warmup %d: %w", i, err)
		}
	}
	// Leading JSON whitespace signals that every connection finished warmup.
	if _, err = io.WriteString(output, "\n"); err != nil {
		return err
	}
	r, evalErr := measure(clients, f, opts)
	if err = json.NewEncoder(output).Encode(r); err != nil {
		return err
	}
	if !r.Passed {
		return errors.Join(errors.New("measurement failed"), evalErr)
	}
	return nil
}

func main() {
	var opts options
	flag.IntVar(&opts.seconds, "seconds", 10, "main load duration, 1..120 s")
	flag.IntVar(&opts.hz, "hz", 25, "requests per second per connection, 1..25")
	flag.IntVar(&opts.window, "window", 5, "reporting window, 1..30 s")
	flag.BoolVar(&opts.burst, "burst", false, "align planned phases across connections")
	flag.Parse()
	if err := run(os.Stdin, os.Stdout, opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
