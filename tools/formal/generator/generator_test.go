package generator

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func testConfig(t *testing.T, profile workload.Profile) Config {
	t.Helper()
	now := time.Now()
	c := Config{
		Plan:     workload.Config{Profile: profile, Readers: 4, Gates: 2, Protocol: workload.Mixed, Seed: 77, FirstRoom: 1024},
		ServerID: 1, RunID: [16]byte{1}, LoginAt: now.Add(time.Second), Origin: now.Add(10 * time.Second), Windows: 10, Parts: 1,
		Rooms: map[int64]Fixture{},
	}
	if profile == workload.G0 || profile == workload.G1 {
		c.Plan.Gates = 1
	}
	p, err := workload.New(c.Plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, room := range p.Rooms() {
		c.Rooms[room.ID] = Fixture{Type: 3, Owner: room.ID + 1000, CreatedAt: now.Unix() - 5}
	}
	return c
}

type fakeSession struct {
	uid                int64
	reader             workload.Reader
	c                  Config
	login, closed      bool
	loseTail, lateTail bool
	beats, details     int
	hook               func(*fakeSession, context.Context, *msg.SCRoomDetail) error
}

func (s *fakeSession) UID() int64 { return s.uid }
func (s *fakeSession) Login(_ context.Context, reconnect bool) error {
	if reconnect || s.login || time.Since(s.c.LoginAt) != s.reader.LoginAt {
		return client.ErrMismatch
	}
	s.login = true
	return nil
}
func (s *fakeSession) Close() error {
	if s.closed {
		return errors.New("double close")
	}
	s.closed = true
	return nil
}
func (s *fakeSession) MeasuredHeartbeat(ctx context.Context) error {
	return s.beat(ctx, true)
}

func (s *fakeSession) Heartbeat(ctx context.Context) error {
	return s.beat(ctx, false)
}

func (s *fakeSession) beat(ctx context.Context, measured bool) error {
	elapsed := time.Since(s.c.Origin)
	if measured != (elapsed >= 0 && elapsed < Warmup+time.Duration(s.c.Windows)*windows.Width) {
		return client.ErrMismatch
	}
	if elapsed >= Warmup+time.Duration(s.c.Windows)*windows.Width {
		if s.loseTail {
			return client.ErrTransport
		}
		if s.lateTail {
			<-ctx.Done()
			time.Sleep(time.Millisecond)
			return ctx.Err()
		}
	}
	if !s.login || s.closed || ctx.Err() != nil {
		return client.ErrTransport
	}
	if !time.Now().Before(s.c.Origin) && time.Since(s.c.Origin)%workload.BeatPeriod != s.reader.BeatPhase {
		return client.ErrMismatch
	}
	s.beats++
	return nil
}
func (s *fakeSession) MeasuredRoomDetail(ctx context.Context, id int64, result *msg.SCRoomDetail) error {
	if !s.login || s.closed || id != s.reader.RoomID {
		return client.ErrMismatch
	}
	s.details++
	result.Code = msg.SCRoomDetail_Succeeded
	result.Room = &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: id, RoomType: 3, CreatedAt: s.c.Rooms[id].CreatedAt,
		Creator: &msg.UserBasicProto{Id: strconv.FormatInt(id+1000, 10)}}}
	if s.hook != nil {
		return s.hook(s, ctx, result)
	}
	return nil
}

type rig struct {
	config   Config
	deps     dependencies
	hooks    Hooks
	sessions []*fakeSession
	output   []windows.Window
}

func setup(t *testing.T, profile workload.Profile) *rig {
	t.Helper()
	c := testConfig(t, profile)
	p, err := workload.New(c.Plan)
	if err != nil {
		t.Fatal(err)
	}
	rr, err := p.Part(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	f := &rig{config: c, sessions: make([]*fakeSession, len(rr))}
	for _, r := range rr {
		f.sessions[r.Slot-1] = &fakeSession{uid: 1<<55 + r.Slot, reader: r, c: c}
	}
	f.deps = dependencies{clock: wallClock{}, events: workload.Reader.Events,
		open: func(_ context.Context, r workload.Reader) (session, int64, error) {
			s := f.sessions[r.Slot-1]
			return s, s.uid, nil
		}}
	f.hooks.Publish = func(_ context.Context, w windows.Window) (*windows.Window, error) {
		f.output = append(f.output, w)
		return nil, nil
	}
	return f
}

func TestVisitorProfiles(t *testing.T) {
	t.Parallel()
	for _, profile := range []workload.Profile{workload.G0, workload.G1, workload.H, workload.HSpread, workload.HBurst, workload.S, workload.SSkew} {
		t.Run(string(profile), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				checkVisitor(t, profile)
			})
		})
	}
}

func checkVisitor(t *testing.T, profile workload.Profile) {
	t.Helper()
	f := setup(t, profile)
	got, err := run(t.Context(), f.config, f.hooks, f.deps)
	if err != nil || got.Sealed != 10 || got.Failed != 0 || got.LoggedIn != len(f.sessions) || got.Closed != got.LoggedIn || got.Measured.OK != got.Measured.Planned {
		t.Fatalf("incomplete run: %v", err)
	}
	if len(f.output) != 10 || time.Since(f.config.Origin) < 7*time.Minute || time.Since(f.config.Origin) >= 7*time.Minute+workload.BeatPeriod || got.TailOK != len(f.sessions) {
		t.Fatal("wrong steady duration")
	}
	for i, w := range f.output {
		if !w.Passed() || w.Index != i || w.Start != 2*time.Minute+time.Duration(i)*30*time.Second || len(w.Users) != len(f.sessions) {
			t.Fatal("wrong window")
		}
	}
	for _, s := range f.sessions {
		if !s.closed || s.beats < 84 || s.details != 14*(s.reader.Planned()-6) {
			t.Fatal("missing scheduled calls")
		}
	}
}

func TestRejectShortOrUnprepared(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, mutate := range []func(*Config){
			func(c *Config) { c.Windows = 9 }, func(c *Config) { c.Parts = 2 },
			func(c *Config) { c.Origin = c.LoginAt }, func(c *Config) { delete(c.Rooms, 1024) },
			func(c *Config) { c.ServerID = 0 }, func(c *Config) { c.Plan.Gates = 3 },
		} {
			f := setup(t, workload.G1)
			mutate(&f.config)
			if _, err := run(t.Context(), f.config, f.hooks, f.deps); err == nil {
				t.Fatal("unsafe config admitted")
			}
			for _, s := range f.sessions {
				if s.login {
					t.Fatal("invalid input reached session")
				}
			}
		}
	})
}

func TestMissingTicksCannotSeal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G1)
		f.deps.events = func(r workload.Reader, start time.Duration) (iter.Seq[workload.Event], error) {
			all, err := r.Events(start)
			if err != nil || start != 2*time.Minute || r.Slot != 1 {
				return all, err
			}
			return slices.Values(slices.Collect(all)[1:]), nil
		}
		got, err := run(t.Context(), f.config, f.hooks, f.deps)
		if !errors.Is(err, windows.ErrEvidence) || got.Sealed != 0 || len(f.output) != 0 {
			t.Fatal("missing event hidden")
		}
	})
}

func TestAlteredTimeKeepsRawFrameButFailsCoverage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G1)
		f.deps.events = func(r workload.Reader, start time.Duration) (iter.Seq[workload.Event], error) {
			all, err := r.Events(start)
			if err != nil || r.Slot != 1 || start != Warmup {
				return all, err
			}
			list := slices.Collect(all)
			for i, e := range list {
				if e.Op == workload.Detail {
					list[i].Due++
					break
				}
			}
			return slices.Values(list), nil
		}
		got, err := run(t.Context(), f.config, f.hooks, f.deps)
		if !errors.Is(err, windows.ErrEvidence) || len(f.output) != 1 || !f.output[0].Passed() || got.Failure == nil || got.Failure.Window != 0 {
			t.Fatal("aggregate success hid changed plan")
		}
	})
}

func TestWarmupMustReachEveryTarget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, workload.G1)
		f.sessions[0].hook = func(s *fakeSession, _ context.Context, _ *msg.SCRoomDetail) error {
			if time.Since(s.c.Origin) < Warmup {
				return client.ErrRoomReadBusy
			}
			return nil
		}
		got, err := run(t.Context(), f.config, f.hooks, f.deps)
		if err == nil || got.Sealed != 0 || got.Warm.Busy != 120 || got.Closed != 4 {
			t.Fatal("unbound visitor entered steady state")
		}
	})
}

func (s *fakeSession) Endpoint() (string, string, string) {
	return string(s.reader.Protocol), "pipe", strconv.FormatInt(s.uid, 10)
}

func TestObservationBarrier(t *testing.T) {
	t.Parallel()
	for _, abort := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			checkObservationBarrier(t, abort)
		})
	}
}

func checkObservationBarrier(t *testing.T, abort bool) {
	t.Helper()
	f := setup(t, workload.G1)
	ready, sealed := 0, 0
	h := Hooks{
		Ready: func(_ context.Context, _ windows.Identity, rows []Binding) error {
			ready++
			if err := f.verifyBindings(rows); err != nil {
				return err
			}
			if abort {
				return ErrOutput
			}
			return nil
		},
		Observed: func(_ context.Context, w windows.Window, rooms map[int64]int64) error {
			if ready != 1 || sealed != w.Index {
				return ErrSetup
			}
			for _, s := range f.sessions {
				if rooms[s.reader.Slot] != s.reader.RoomID {
					return ErrIdentity
				}
			}
			sealed++
			return nil
		},
	}
	got, err := run(t.Context(), f.config, h, f.deps)
	if ready != 1 || got.Closed != len(f.sessions) {
		t.Fatal("bad barrier or cleanup")
	}
	if abort {
		if !errors.Is(err, ErrOutput) || sealed != 0 || got.Warm.OK != 0 {
			t.Fatal("continued without ready")
		}
	} else if err != nil || sealed != 10 || got.TailOK != len(f.sessions) {
		t.Fatal("missing observed window or tail")
	}
}
func (f *rig) verifyBindings(rows []Binding) error {
	if len(rows) != len(f.sessions) || !time.Now().Before(f.config.Origin) {
		return ErrSetup
	}
	for i, row := range rows {
		if row.Slot != int64(i+1) || row.UID != f.sessions[i].uid || row.Connection != strconv.FormatInt(row.UID, 10) {
			return ErrIdentity
		}
	}
	return nil
}
