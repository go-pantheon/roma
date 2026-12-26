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
