package generator

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func TestReviewBoundary(t *testing.T) {
	t.Parallel()
	if o, e := outcome(nil, time.Second, workload.Detail); o != "ok" || e != nil {
		t.Error("exact deadline lost")
	}
	if _, e := outcome(client.ErrMismatch, time.Second+1, workload.Detail); !errors.Is(e, ErrIdentity) {
		t.Error("late mismatch hidden")
	}
}

func TestReviewAllBusy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G1)
		for _, s := range f.sessions {
			s.hook = func(s *fakeSession, _ context.Context, _ *msg.SCRoomDetail) error {
				if s.details > 120 && s.details <= 150 {
					return client.ErrRoomReadBusy
				}
				return nil
			}
		}
		r, err := run(t.Context(), f.config, f.hooks, f.deps)
		if !errors.Is(err, ErrThreshold) || r.Sealed != 10 || r.Failed != 1 {
			t.Fatal("complete refusals interrupted")
		}
	})
}

func TestLostTailBlocksSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G0)
		f.sessions[0].loseTail = true
		r, err := run(t.Context(), f.config, f.hooks, f.deps)
		if err == nil || r.Failure == nil || r.Failure.Stage != "tail" || r.Failure.Outcome != "disconnect" || r.TailOK >= r.LoggedIn || r.Measured.Remaining() != 0 {
			t.Fatal("idle loss hidden by close")
		}
	})
}

func TestLateTailIsStrict(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G0)
		f.sessions[0].lateTail = true
		r, err := run(t.Context(), f.config, f.hooks, f.deps)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrLate) || r.Failure == nil || r.Failure.Stage != "tail" || r.Failure.Late || r.TailOK >= r.LoggedIn || r.Measured.Timeout != 0 || r.Measured.Late != 0 {
			t.Fatal("late tail counted as a measured tick or accepted")
		}
	})
}

func TestMeasuredReplyPriority(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"exact", "mismatch", "duplicate"} {
		synctest.Test(t, func(t *testing.T) {
			f := setup(t, workload.G1)
			f.sessions[0].hook = func(s *fakeSession, ctx context.Context, v *msg.SCRoomDetail) error {
				if s.details != 121 {
					return nil
				}
				<-ctx.Done()
				if mode == "exact" {
					return nil
				}
				time.Sleep(time.Millisecond)
				if mode == "duplicate" {
					return client.ErrDuplicate
				}
				v.Room.Basic.Id++
				return nil
			}
			r, err := run(t.Context(), f.config, f.hooks, f.deps)
			if r.Measured.Timeout != 0 || r.Measured.Late != 0 || !f.sessions[0].closed {
				t.Fatal("incorrect timeout or unclosed session")
			}
			if mode == "exact" {
				// The tick succeeds at one second even though the window fails its latency threshold.
				if !errors.Is(err, ErrThreshold) || r.Sealed != 10 || r.Measured.OK != r.Measured.Planned || f.sessions[0].details != 420 {
					t.Fatalf("inclusive deadline lost: %v counts=%+v details=%d sealed=%d", err, r.Measured, f.sessions[0].details, r.Sealed)
				}
				return
			}
			if !errors.Is(err, ErrIdentity) || r.Failure == nil || r.Failure.Outcome != mode || r.Measured.Errors != 1 || f.sessions[0].details != 121 {
				t.Fatal("late invalid reply reclassified or replayed")
			}
		})
	}
}
