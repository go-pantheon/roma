// Package pressure replays component-level admission on Roma's actor.Group.
package pressure

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
)

const depthLimit = 64

var errBoundary = errors.New("unexpected hot-key admission")

type Report struct {
	Scope     string  `json:"scope"`
	Passed    bool    `json:"passed"`
	HotPeak   int     `json:"hot_admitted_peak"`
	WaitPeak  int     `json:"hot_waiting_peak"`
	RunPeak   int     `json:"hot_running_peak"`
	WaitNS    []int64 `json:"hot_queued_to_callback_ns"`
	KeyFull   int     `json:"single_key_full"`
	KeysFull  int     `json:"active_keys_full"`
	Cold      int     `json:"cold_success"`
	Canceled  int     `json:"queued_canceled"`
	Completed int     `json:"hot_completed_before_recovery"`
	Remaining int     `json:"hot_admitted_after_drain"`
	Recovered int     `json:"hot_success_after_drain"`
}

type probe struct {
	group                      *actor.Group[int]
	hold                       chan struct{}
	workers                    sync.WaitGroup
	mu                         sync.Mutex
	report                     Report
	admitted, waiting, running int
}

// Group.Do evaluates Done in its token select after admit. Observe that edge
// once, without inferring admission from goroutine scheduling or sleeps.
type observed struct {
	context.Context
	once    sync.Once
	onAdmit func()
}

func (o *observed) Done() <-chan struct{} {
	o.once.Do(o.onAdmit)
	return o.Context.Done()
}

func (p *probe) hot(ctx context.Context, leader bool, ready chan struct{}) error {
	var admittedAt time.Time
	ran := false
	o := &observed{Context: ctx, onAdmit: func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		admittedAt = time.Now()
		p.admitted++
		p.report.HotPeak = max(p.report.HotPeak, p.admitted)
		if !leader {
			p.waiting++
			p.report.WaitPeak = max(p.report.WaitPeak, p.waiting)
			close(ready)
		}
	}}
	err := p.group.Do(o, 1, func() error {
		delay := time.Since(admittedAt)
		p.mu.Lock()
		ran = true
		p.running++
		p.report.RunPeak = max(p.report.RunPeak, p.running)
		if leader {
			close(ready)
		} else {
			p.waiting--
			p.report.WaitNS = append(p.report.WaitNS, delay.Nanoseconds())
		}
		p.mu.Unlock()
		select {
		case <-p.hold:
		case <-ctx.Done():
		}
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
		return ctx.Err()
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	if !admittedAt.IsZero() {
		p.admitted--
		if !ran && !leader {
			p.waiting--
			if errors.Is(err, context.Canceled) {
				p.report.Canceled++
			}
		}
	}
	if ran && err == nil {
		p.report.Completed++
	}
	return err
}

// The leader holds the token throughout admission, so a waiter can only
// announce admission or return a rejection, never finish successfully.
func (p *probe) launch(ctx context.Context, leader, full bool) (<-chan error, error) {
	ready := make(chan struct{})
	done := make(chan error, 1)
	p.workers.Go(func() { done <- p.hot(ctx, leader, ready) })
	select {
	case <-ready:
		if !full {
			return done, nil
		}
		return nil, fmt.Errorf("%w: accepted overflow", errBoundary)
	case err := <-done:
		if full && errors.Is(err, actor.ErrBusy) {
			p.report.KeyFull++
			return nil, nil
		}
		return nil, fmt.Errorf("%w: returned %w", errBoundary, err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *probe) control(ctx context.Context) error {
	// Key 1 is still saturated. Holding key 2 exhausts the two-key budget.
	err := p.group.Do(ctx, 2, func() error {
		err := p.group.Do(ctx, 3, func() error { return errors.New("third key executed") })
		if !errors.Is(err, actor.ErrBusy) {
			return fmt.Errorf("active-key limit: %w", err)
		}
		p.report.KeysFull++
		return nil
	})
	if err == nil {
		p.report.Cold++
	}
	return err
}

func (p *probe) fill(ctx context.Context) error {
	if _, err := p.launch(ctx, true, false); err != nil {
		return err
	}
	queued, cancel := context.WithCancel(ctx)
	defer cancel()
	victim, err := p.launch(queued, false, false)
	if err != nil {
		return err
	}
	for range depthLimit - 2 {
		if _, err = p.launch(ctx, false, false); err != nil {
			return err
		}
	}
	if _, err = p.launch(ctx, false, true); err != nil {
		return err
	}
	if err = p.control(ctx); err != nil {
		return err
	}
	cancel()
	if err = <-victim; !errors.Is(err, context.Canceled) {
		return fmt.Errorf("queued cancellation: %w", err)
	}
	if _, err = p.launch(ctx, false, false); err != nil {
		return err
	}
	_, err = p.launch(ctx, false, true)
	return err
}

func replay(parent context.Context, depth int) (Report, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	p := &probe{group: actor.New[int](2, depth), hold: make(chan struct{}), report: Report{Scope: "roma/pkg/actor"}}
	defer p.group.Stop()
	err := p.fill(ctx)
	close(p.hold)
	p.workers.Wait()
	r := p.report
	r.Remaining = p.admitted
	if err != nil {
		return r, err
	}
	if r.Remaining != 0 || p.waiting != 0 || p.running != 0 || r.Completed != depthLimit ||
		r.HotPeak != depthLimit || r.WaitPeak != depthLimit-1 || r.RunPeak != 1 || len(r.WaitNS) != depthLimit-1 ||
		r.Canceled != 1 || r.KeyFull != 2 || r.KeysFull != 1 || r.Cold != 1 {
		return r, fmt.Errorf("unexpected drain: waiting=%d running=%d report=%+v", p.waiting, p.running, r)
	}
	err = p.group.Do(ctx, 1, func() error { r.Recovered++; return nil })
	if err != nil {
		return r, err
	}
	if r.Recovered != 1 {
		return r, errors.New("missing or repeated recovery callback")
	}
	r.Passed = true
	return r, nil
}

func Run() (Report, error) { return replay(context.Background(), depthLimit) }
