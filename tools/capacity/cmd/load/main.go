// Command load runs a bounded, one-room visitor workload against the local test gates.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/go-pantheon/roma/tools/capacity/meter"
	"github.com/go-pantheon/roma/tools/capacity/wire"
)

type fixture struct {
	TCP, WS string
	Created int64
	Tokens  []string
}

type options struct {
	seconds, hz, window int
	burst               bool
}

func schedule(index, count, seconds, hz int, burst bool) []meter.Slot {
	group := "tcp/detail/hot"
	if index%2 != 0 {
		group = "ws/detail/hot"
	}
	slots := make([]meter.Slot, seconds*hz)
	phase := index
	if burst {
		phase = 0
	}
	for i := range slots {
		slots[i] = meter.Slot{ID: int64(i*count + index + 1), Group: group, Due: time.Second * time.Duration(i*count+phase) / time.Duration(hz*count)}
	}
	return slots
}

// A slow connection only delays its own reader. Never send a backlog after a stall.
func drive(start time.Time, slots []meter.Slot, period time.Duration, detail func(time.Time) error) []meter.Event {
	events := make([]meter.Event, 0, len(slots))
	var busyUntil time.Duration
	for _, slot := range slots {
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
			if err != nil {
				event.Outcome = "error"
				if event.End-slot.Due >= time.Second {
					event.Outcome = "timeout"
				}
				return append(events, event)
			}
		}
		events = append(events, event)
	}
	return events
}

type result struct {
	Reports []meter.Report `json:"reports"`
	Events  []meter.Event  `json:"events"`
	Passed  bool           `json:"passed"`
}

func measure(clients []*wire.Client, created int64, opts options) (result, error) {
	count := len(clients)
	plans := make([][]meter.Slot, count)
	observations := make([][]meter.Event, count)
	for i := range clients {
		plans[i] = schedule(i, count, opts.seconds, opts.hz, opts.burst)
	}
	start := time.Now().Add(100 * time.Millisecond)
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			observations[i] = drive(start, plans[i], time.Second/time.Duration(opts.hz), func(deadline time.Time) error {
				return c.Detail(deadline, 72, 17, created)
			})
		})
	}
	wg.Wait()
	time.Sleep(time.Until(start.Add(time.Duration(opts.seconds) * time.Second)))
	size := count * opts.seconds * opts.hz
	plan := make([]meter.Slot, 0, size)
	events := make([]meter.Event, 0, size)
	for i := range clients {
		plan = append(plan, plans[i]...)
		events = append(events, observations[i]...)
	}
	reports, err := meter.Evaluate(plan, events, time.Duration(opts.window)*time.Second)
	passed := err == nil
	for _, r := range reports {
		passed = passed && r.Passed
	}
	return result{reports, events, passed}, err
}

func run(input io.Reader, output io.Writer, opts options) (err error) {
	var f fixture
	if json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&f) != nil || f.Created <= 0 || len(f.Tokens) < 2 || len(f.Tokens) > 128 || len(f.Tokens)%2 != 0 {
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
		if err = c.Detail(time.Now().Add(time.Second), 72, 17, f.Created); err != nil {
			return fmt.Errorf("warmup %d: %w", i, err)
		}
	}
	// Leading JSON whitespace signals that every connection finished warmup.
	if _, err = io.WriteString(output, "\n"); err != nil {
		return err
	}
	r, evalErr := measure(clients, f.Created, opts)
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
	flag.IntVar(&opts.seconds, "seconds", 10, "measurement duration, 1..120 s")
	flag.IntVar(&opts.hz, "hz", 25, "requests per second per connection, 1..25")
	flag.IntVar(&opts.window, "window", 5, "reporting window, 1..30 s")
	flag.BoolVar(&opts.burst, "burst", false, "align planned phases across connections")
	flag.Parse()
	if err := run(os.Stdin, os.Stdout, opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
