package generator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func TestExplicitRefusalsKeepSessionAndOriginalCounts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G1)
		s := f.sessions[0]
		s.hook = func(s *fakeSession, _ context.Context, _ *msg.SCRoomDetail) error {
			switch s.details {
			case 121:
				return client.ErrRoomReadBusy
			case 122:
				return client.ErrRoomCommandWindowFull
			case 123:
				return client.ErrRoomReadWindowFull
			default:
				return nil
			}
		}
		got, err := run(t.Context(), f.config, f.hooks, f.deps)
		m := got.Measured
		if !errors.Is(err, ErrThreshold) || got.Failed != 1 || got.Sealed != 10 || got.FirstRefusal == nil || got.FirstRefusal.Window != 0 || got.FirstRefusal.Slot != 1 {
			t.Fatal("first refusal not located")
		}
		if s.details != 420 || !s.closed || m.Busy != 1 || m.Full != 2 || m.Remaining() != 0 || m.OK != m.Planned-3 {
			t.Fatal("refusal replayed or stream lost")
		}
		var busy, full int
		for _, g := range f.output[0].Groups {
			busy += g.Busy
			full += g.Full
		}
		if busy != 1 || full != 2 || f.output[0].Passed() || !f.output[1].Passed() {
			t.Fatal("lost raw refusal evidence")
		}
	})
}

func TestFailClosedWithoutReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		want   error
		mutate func(*fakeSession, *msg.SCRoomDetail) error
	}{
		{"wrong-room", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error { v.Room.Basic.Id++; return nil }},
		{"changed-owner", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error { v.Room.Basic.Creator.Id = "private-data"; return nil }},
		{"lost-room", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error { v.Code = msg.SCRoomDetail_ErrRoomNotFound; return nil }},
		{"member", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error {
			v.Room.Members = map[int64]*msg.RoomMemberProto{9: {}}
			return nil
		}},
		{"request", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error { v.Room.Requests = []int64{1}; return nil }},
		{"invite", ErrIdentity, func(_ *fakeSession, v *msg.SCRoomDetail) error { v.Room.Invitees = []int64{2}; return nil }},
		{"generation", ErrIdentity, func(s *fakeSession, _ *msg.SCRoomDetail) error { s.uid++; return nil }},
		{"unknown", ErrUnknown, func(_ *fakeSession, _ *msg.SCRoomDetail) error { return errors.New("private-data") }},
		{"unconfirmed", ErrUnknown, func(_ *fakeSession, _ *msg.SCRoomDetail) error { return client.ErrOutcomeUnknown }},
		{"disconnect", windows.ErrDisconnect, func(_ *fakeSession, _ *msg.SCRoomDetail) error { return client.ErrTransport }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := setup(t, workload.G1)
				f.sessions[0].hook = func(s *fakeSession, _ context.Context, v *msg.SCRoomDetail) error {
					if s.details == 151 {
						return tc.mutate(s, v)
					}
					return nil
				}
				got, err := run(t.Context(), f.config, f.hooks, f.deps)
				if !errors.Is(err, tc.want) || got.Failure == nil || got.Failure.Window != 1 || got.Failure.Slot != 1 || got.Measured.Errors != 1 || got.Measured.Remaining() == 0 || got.Closed != 4 || f.sessions[0].details != 151 {
					t.Fatalf("lost failure or replay: %v", err)
				}
				data, marshalErr := json.Marshal(got)
				if marshalErr != nil || strings.Contains(string(data)+err.Error(), "private-data") || strings.Contains(string(data), f.sessions[0].reader.Account) {
					t.Fatal("private data reached diagnostics")
				}
			})
		})
	}
}

func TestDeadlineAndLateSuccessRemainTimeouts(t *testing.T) {
	t.Parallel()
	for _, late := range []int64{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			f := setup(t, workload.G1)
			f.sessions[0].hook = func(s *fakeSession, ctx context.Context, _ *msg.SCRoomDetail) error {
				if s.details != 121 {
					return nil
				}
				<-ctx.Done()
				if late == 1 {
					time.Sleep(time.Millisecond)
					return nil
				}
				return ctx.Err()
			}
			r, err := run(t.Context(), f.config, f.hooks, f.deps)
			if !errors.Is(err, context.DeadlineExceeded) || r.Failure == nil || r.Failure.End-r.Failure.Due != time.Second+time.Duration(late)*time.Millisecond ||
				r.Measured.Timeout != 1 || r.Measured.Late != late || r.Measured.Remaining() == 0 || r.Sealed != 0 || f.sessions[0].details != 121 {
				t.Fatal("timeout reclassified or replayed")
			}
		})
	}
}

func TestCancelInFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.H)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.sessions[0].hook = func(_ *fakeSession, call context.Context, _ *msg.SCRoomDetail) error {
			cancel()
			<-call.Done()
			return call.Err()
		}
		r, err := run(ctx, f.config, f.hooks, f.deps)
		if !errors.Is(err, context.Canceled) || r.Closed != len(f.sessions) || len(f.output) != 0 || r.Warm.Remaining() == 0 {
			t.Fatal("cancellation lost")
		}
	})
}

func TestLoginUIDMustBeDistinctAndKnown(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*rig){
		func(f *rig) { f.sessions[0].uid = f.sessions[1].uid },
		func(f *rig) { f.sessions[0].uid = f.config.Rooms[1024].Owner },
		func(f *rig) {
			f.deps.open = func(_ context.Context, r workload.Reader) (session, int64, error) {
				s := f.sessions[r.Slot-1]
				return s, s.uid + 1, nil
			}
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := setup(t, workload.G1)
			change(f)
			r, err := run(t.Context(), f.config, f.hooks, f.deps)
			if !errors.Is(err, ErrIdentity) || r.Sealed != 0 || r.Warm.OK != 0 {
				t.Fatal("false reader identity admitted")
			}
		})
	}
}

type delayed struct {
	wallClock
	at time.Time
}

func (c delayed) Wait(ctx context.Context, due time.Time) error {
	if due.Equal(c.at) {
		due = due.Add(81 * time.Millisecond)
	}
	return c.wallClock.Wait(ctx, due)
}

func TestMissesAreNotCaughtUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.H)
		f.deps.clock = delayed{at: f.config.Origin.Add(Warmup)}
		for _, s := range f.sessions {
			if s.reader.Kind == workload.Hot && s.reader.DetailPhase == 0 {
				s.hook = func(_ *fakeSession, _ context.Context, _ *msg.SCRoomDetail) error {
					if time.Since(f.config.Origin) == Warmup+time.Second {
						time.Sleep(82 * time.Millisecond)
					}
					return nil
				}
			}
		}
		r, err := run(t.Context(), f.config, f.hooks, f.deps)
		if err != nil && !errors.Is(err, ErrThreshold) {
			t.Fatal("unexpected generator stop")
		}
		m := r.Measured
		if r.FirstMiss == nil || m.MissedLate < 2 || m.MissedBusy < 2 || m.Remaining() != 0 || r.Sealed != 10 {
			t.Fatal("missing scheduler or in-flight misses")
		}
	})
}

func TestOutputFailureStopsAtBarrier(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G0)
		f.hooks.Publish = func(context.Context, windows.Window) (*windows.Window, error) { return nil, errors.New("private-data") }
		got, err := run(t.Context(), f.config, f.hooks, f.deps)
		if !errors.Is(err, ErrOutput) || got.Sealed != 1 || got.Closed != 4 || strings.Contains(err.Error(), "private-data") {
			t.Fatal("output failure hidden")
		}
	})
}
