package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"google.golang.org/protobuf/proto"
)

const (
	aID    int64 = 1<<54 + 1
	bID    int64 = 1<<54 + 2
	roomID int64 = 1<<55 + 9
)

type fixture struct {
	t       *testing.T
	fault   string
	step    int
	acked   int
	lists   int
	created int64
	beats   [2][]time.Time
	reads   [2]int
}

type actor struct {
	*fixture
	i int
}

func (a actor) UID() int64 { return []int64{aID, bID}[a.i] }
func (a actor) Heartbeat(ctx context.Context) error {
	a.verifyBudget(ctx)
	a.beats[a.i] = append(a.beats[a.i], time.Now())
	return nil
}

func (f *fixture) verifyBudget(ctx context.Context) {
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Second || ctx.Err() != nil {
		f.t.Fatal("unbounded call")
	}
}

func (f *fixture) checkpoint(v int, next checkpoint, input io.Writer) (<-chan int, error) {
	if v != f.step || v != f.acked+1 || f.reads != [2]int{v, v} {
		f.t.Fatal("missing view or out-of-order checkpoint")
	}
	c, err := next(v)
	if err != nil {
		return nil, err
	}
	if f.fault == "no receipt" {
		return c, nil
	}
	time.AfterFunc(1200*time.Millisecond, func() {
		if f.fault == "wrong receipt" {
			v++
		}
		f.acked = v
		if _, err := fmt.Fprintf(input, "ack %d\n", v); err != nil {
			f.t.Error("witness write failed")
		}
	})
	return c, nil
}

func user(uid int64) *msg.UserBasicProto { return &msg.UserBasicProto{Id: strconv.FormatInt(uid, 10)} }

func (f *fixture) view(i int) *msg.RoomProto {
	b := &msg.RoomBasicProto{Id: roomID, RoomType: 4, Creator: user(aID), CreatedAt: f.created}
	r := &msg.RoomProto{Basic: b}
	if i == 0 || f.step == 3 {
		r.Members = map[int64]*msg.RoomMemberProto{aID: {User: user(aID), JoinedAt: f.created}}
	}
	if f.step == 2 && (i == 0 || f.fault == "leak") {
		r.Requests = []int64{bID}
	}
	if f.step == 3 {
		r.Members[bID] = &msg.RoomMemberProto{User: user(bID), JoinedAt: f.created + 1}
		if f.fault == "member" {
			r.Members[bID].User = user(aID)
		}
		if f.fault == "creator" {
			r.Basic.Creator = user(bID)
		}
		if f.fault == "time" {
			r.Basic.CreatedAt++
		}
		if f.fault == "invitation" {
			r.Invitees = []int64{aID}
		}
	}
	if f.step == 4 && f.fault == "left" && i == 1 {
		r.Members = map[int64]*msg.RoomMemberProto{bID: {User: user(bID)}}
	}
	return r
}

func (a actor) Room(ctx context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	a.verifyBudget(ctx)
	if op == seq.RoomSeq_RoomList {
		if id != 0 || a.acked != a.step || a.step != []int{1, 5}[a.lists] {
			a.t.Fatal("list before directory receipt or wrong route")
		}
		a.lists++
		r := out.(*msg.SCRoomList)
		r.Code = msg.SCRoomList_Succeeded
		if a.step == 1 || a.fault == "residual" {
			r.Rooms = append(r.Rooms, a.view(1).Basic)
		}
		return nil
	}
	if id != roomID {
		a.t.Fatal("room route changed")
	}
	if op == seq.RoomSeq_RoomDetail {
		if in.(*msg.CSRoomDetail).RoomId != roomID || a.reads[a.i] != a.step-1 {
			a.t.Fatal("detail order or body")
		}
		a.reads[a.i]++
		if a.fault == "busy" && a.step == 2 {
			return client.ErrRejected
		}
		if a.fault == "flow budget" && a.step == 2 {
			time.Sleep(750 * time.Millisecond)
		}
		r := out.(*msg.SCRoomDetail)
		if a.step == 5 && a.fault != "tombstone" {
			r.Code = msg.SCRoomDetail_ErrRoomNotFound
			return nil
		}
		r.Code = msg.SCRoomDetail_Succeeded
		r.Room = a.view(a.i)
		return nil
	}
	a.change(op, in, out)
	if a.fault == "unknown write" && a.step == 2 {
		return client.ErrOutcomeUnknown
	}
	return nil
}

func (a actor) change(op seq.RoomSeq, in, out proto.Message) {
	if a.acked != a.step || a.i != a.step%2 {
		a.t.Fatal("wrong actor or unconfirmed write")
	}
	a.step++
	var want proto.Message
	switch a.step {
	case 1:
		if op != seq.RoomSeq_CreateRoom {
			a.t.Fatal("expected create")
		}
		want = &msg.CSCreateRoom{RoomType: 4}
		a.created = time.Now().Unix()
		r := out.(*msg.SCCreateRoom)
		r.Code = msg.SCCreateRoom_Succeeded
		r.Room = a.view(0)
	case 2:
		if op != seq.RoomSeq_RequestToJoinRoom || a.lists != 1 {
			a.t.Fatal("expected join after list")
		}
		want = &msg.CSRequestToJoinRoom{RoomId: roomID}
		out.(*msg.SCRequestToJoinRoom).Code = msg.SCRequestToJoinRoom_Succeeded
		if a.fault == "flow budget" {
			time.Sleep(750 * time.Millisecond)
		}
		if a.fault == "timeout" {
			time.Sleep(time.Second + time.Millisecond)
		}
	case 3:
		if op != seq.RoomSeq_ApproveRequestToJoinRoom {
			a.t.Fatal("expected approval")
		}
		want = &msg.CSApproveRequestToJoinRoom{UserId: bID}
		out.(*msg.SCApproveRequestToJoinRoom).Code = msg.SCApproveRequestToJoinRoom_Succeeded
		if a.fault == "reject" {
			out.(*msg.SCApproveRequestToJoinRoom).Code = msg.SCApproveRequestToJoinRoom_ErrUnauthorized
		}
	case 4:
		if op != seq.RoomSeq_LeaveRoom {
			a.t.Fatal("expected leave")
		}
		want = &msg.CSLeaveRoom{RoomId: roomID}
		out.(*msg.SCLeaveRoom).Code = msg.SCLeaveRoom_Succeeded
	case 5:
		if op != seq.RoomSeq_CloseRoom {
			a.t.Fatal("expected close")
		}
		want = &msg.CSCloseRoom{RoomId: roomID}
		out.(*msg.SCCloseRoom).Code = msg.SCCloseRoom_Succeeded
	default:
		a.t.Fatal("extra write")
	}
	if !proto.Equal(in, want) {
		a.t.Fatal("wrong request")
	}
}

func TestSmoke(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fault string
		last  int
	}{
		{"", 5}, {"wrong receipt", 1}, {"no receipt", 1}, {"leak", 2}, {"timeout", 2}, {"flow budget", 2}, {"reject", 3},
		{"busy", 2}, {"unknown write", 2},
		{"creator", 3}, {"member", 3}, {"time", 3}, {"invitation", 3}, {"left", 4}, {"tombstone", 5}, {"residual", 5},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := &fixture{t: t, fault: tc.fault}
				f.verify(tc.last)
			})
		})
	}
}

func (f *fixture) verify(last int) {
	t := f.t
	reader, writer := io.Pipe()
	defer func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}()
	var output bytes.Buffer
	next := witness(reader, &output)
	confirm := func(v int) (<-chan int, error) { return f.checkpoint(v, next, writer) }
	var r report
	err := exercise(t.Context(), [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
	if f.step != last || (err == nil) != (f.fault == "") {
		t.Fatalf("stopped at %d, err=%v", f.step, err)
	}
	if r.Planned != r.OK+r.Rejected+r.Errors+r.Timeout+r.Unsent {
		t.Fatal("unbalanced receipt")
	}
	if f.fault != "" {
		f.verifyFailure(r, err)
		return
	}
	if f.lists != 2 || f.acked != 5 || r.Confirmed != 5 || r.Unsent != 0 || r.OK < 21 || r.WaitMS < 6000 {
		t.Fatal("incomplete smoke")
	}
	for v := 1; v <= 5; v++ {
		line, readErr := output.ReadString('\n')
		if readErr != nil || line != fmt.Sprintf("{\"checkpoint\":%d}\n", v) {
			t.Fatal("wrong checkpoint event")
		}
	}
	if output.Len() != 0 {
		t.Fatal("unexpected output")
	}
	f.verifyBeats()
}

func (f *fixture) verifyFailure(r report, err error) {
	result, code := outcome(err)
	switch f.fault {
	case "timeout", "flow budget":
		if !errors.Is(err, context.DeadlineExceeded) || r.Timeout != 1 {
			f.t.Fatal("late success counted")
		}
	case "reject":
		if r.Rejected != 1 {
			f.t.Fatal("approval rejection misclassified")
		}
	case "busy":
		if result != "FAIL" || code != 1 || r.Rejected != 1 || r.Errors != 0 || r.Confirmed != 1 {
			f.t.Fatal("busy detail should stop as a confirmed rejection")
		}
	case "unknown write":
		if result != "PENDING" || code != 2 || r.Errors != 1 || r.Rejected != 0 || r.Confirmed != 1 {
			f.t.Fatal("unconfirmed join should stop pending reconciliation")
		}
	case "no receipt":
		f.verifyNoReceipt(r, err, result, code)
	}
}

func (f *fixture) verifyNoReceipt(r report, err error, result string, code int) {
	f.t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) || result != "PENDING" || code != 2 {
		f.t.Fatalf("no receipt outcome mismatch: err=%v result=%s code=%d", err, result, code)
	}
	if r.Stage != "checkpoint" || r.Confirmed != 0 || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 {
		f.t.Fatalf("no receipt status mismatch: %+v", r)
	}
	if r.OK != 10 || r.Planned != 24 || r.Unsent != 14 || r.WaitMS != 10000 {
		f.t.Fatalf("no receipt counts mismatch: %+v", r)
	}
}

func (f *fixture) nextBeatDue() time.Time {
	next0 := f.beats[0][len(f.beats[0])-1].Add(period)
	next1 := f.beats[1][len(f.beats[1])-1].Add(period)
	if next1.Before(next0) {
		return next1
	}
	return next0
}

func (f *fixture) assertConfirmDeadlineTimeout(err error, r report) {
	f.t.Helper()
	assertBalanced(f.t, r)
	if !errors.Is(err, context.DeadlineExceeded) || f.step != 1 || r.Confirmed != 0 {
		f.t.Fatalf("ack at deadline outcome mismatch: err=%v step=%d report=%+v", err, f.step, r)
	}
	if r.Stage != "checkpoint" || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 {
		f.t.Fatalf("ack at deadline status mismatch: %+v", r)
	}
	if r.OK != 10 || r.Planned != 24 || r.Unsent != 14 || r.WaitMS != 10000 || len(f.beats[0])+len(f.beats[1]) != 7 {
		f.t.Fatalf("ack at deadline counts mismatch: beats=[%d,%d] report=%+v", len(f.beats[0]), len(f.beats[1]), r)
	}
}

func (f *fixture) delayedCheckpoint(v int, next checkpoint, input io.Writer, delay time.Duration) (<-chan int, error) {
	if v != f.step || v != f.acked+1 || f.reads != [2]int{v, v} {
		f.t.Fatal("missing view or out-of-order checkpoint")
	}
	c, err := next(v)
	if err != nil {
		return nil, err
	}
	time.AfterFunc(delay, func() {
		f.acked = v
		if _, writeErr := fmt.Fprintf(input, "ack %d\n", v); writeErr != nil {
			f.t.Error("witness write failed")
		}
	})
	return c, nil
}

func (f *fixture) assertCheckpointEvents(output *bytes.Buffer) {
	f.t.Helper()
	for v := 1; v <= 5; v++ {
		line, readErr := output.ReadString('\n')
		if readErr != nil || line != fmt.Sprintf("{\"checkpoint\":%d}\n", v) {
			f.t.Fatal("wrong checkpoint event")
		}
	}
	if output.Len() != 0 {
		f.t.Fatal("unexpected output")
	}
}

func (f *fixture) verifyBeats() {
	t := f.t
	for _, beats := range f.beats {
		if len(beats) < 2 || !slices.IsSortedFunc(beats, time.Time.Compare) {
			t.Fatal("missing heartbeats")
		}
		for i := 1; i < len(beats); i++ {
			if beats[i].Sub(beats[i-1]) != 5*time.Second {
				t.Fatal("heartbeat drift")
			}
		}
	}
	if f.beats[0][0].Equal(f.beats[1][0]) {
		t.Fatal("heartbeats synchronized")
	}
}

func assertBalanced(t *testing.T, r report) {
	t.Helper()
	if r.Planned != r.OK+r.Rejected+r.Errors+r.Timeout+r.Unsent {
		t.Fatalf("unbalanced receipt: %+v", r)
	}
}

type hookPlayer struct {
	uid   int64
	onHit func(context.Context) error
}

func (p hookPlayer) UID() int64                          { return p.uid }
func (p hookPlayer) Heartbeat(ctx context.Context) error { return p.onHit(ctx) }
func (p hookPlayer) Room(context.Context, int64, seq.RoomSeq, proto.Message, proto.Message) error {
	return errors.New("unexpected room call")
}

type uncanceledDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c uncanceledDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c uncanceledDeadlineContext) Done() <-chan struct{}       { return nil }
func (c uncanceledDeadlineContext) Err() error                  { return nil }

type cancelOnDoneContext struct {
	context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnDoneContext) Done() <-chan struct{} {
	c.once.Do(c.cancel)
	return c.Context.Done()
}

func runCancelBeforeLoop(t *testing.T) {
	f := &fixture{t: t}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	confirm := func(int) (<-chan int, error) {
		time.Sleep(time.Until(f.nextBeatDue()))
		cancel()
		return make(chan int), nil
	}
	var r report
	err := exercise(ctx, [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
	assertBalanced(t, r)
	if !errors.Is(err, context.Canceled) || r.Stage != "checkpoint" || r.Confirmed != 0 {
		t.Fatalf("pre-loop cancel outcome mismatch: err=%v report=%+v", err, r)
	}
	if r.Planned != 21 || r.OK != 7 || r.Unsent != 14 || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 ||
		len(f.beats[0]) != 2 || len(f.beats[1]) != 2 {
		t.Fatalf("pre-loop cancel counts mismatch: beats=[%d,%d] report=%+v", len(f.beats[0]), len(f.beats[1]), r)
	}
}

func runCancelMidConfirm(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var beats [2]int
	p0 := hookPlayer{uid: aID, onHit: func(callCtx context.Context) error {
		if d, ok := callCtx.Deadline(); !ok || time.Until(d) > time.Second || callCtx.Err() != nil {
			t.Fatal("unbounded call")
		}
		beats[0]++
		cancel()
		return nil
	}}
	p1 := hookPlayer{uid: bID, onHit: func(context.Context) error {
		beats[1]++
		t.Fatal("canceled beat should not fire")
		return nil
	}}
	start := time.Now()
	r := report{Planned: 4, OK: 4, Heartbeats: [2]int{2, 2}}
	s := smoke{
		players: [2]player{p0, p1},
		report:  &r,
		due:     [2]time.Time{start.Add(time.Second), start.Add(time.Second)},
	}
	err := s.confirm(ctx, func(int) (<-chan int, error) { return make(chan int), nil }, 1)
	assertBalanced(t, r)
	if !errors.Is(err, context.Canceled) || r.Stage != "checkpoint" || r.Confirmed != 0 {
		t.Fatalf("mid-confirm cancel outcome mismatch: err=%v report=%+v", err, r)
	}
	if r.Planned != 5 || r.OK != 5 || r.Unsent != 0 || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 ||
		beats != [2]int{1, 0} {
		t.Fatalf("mid-confirm cancel counts mismatch: beats=%v report=%+v", beats, r)
	}
}

func runCancelSelectDualReady(t *testing.T) {
	baseCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx := &cancelOnDoneContext{Context: baseCtx, cancel: cancel}
	var beats [2]int
	p0 := hookPlayer{uid: aID, onHit: func(context.Context) error {
		beats[0]++
		t.Fatal("canceled beat should not fire")
		return nil
	}}
	p1 := hookPlayer{uid: bID, onHit: func(context.Context) error {
		beats[1]++
		t.Fatal("unexpected second player beat")
		return nil
	}}
	start := time.Now()
	r := report{Stage: "checkpoint", Planned: 4, OK: 4, Heartbeats: [2]int{2, 2}}
	s := smoke{
		players: [2]player{p0, p1},
		report:  &r,
		due:     [2]time.Time{start, start.Add(5 * time.Second)},
	}
	err := s.wait(ctx, make(chan int), 1)
	assertBalanced(t, r)
	if !errors.Is(err, context.Canceled) || r.Stage != "checkpoint" || r.Confirmed != 0 {
		t.Fatalf("dual-ready select cancel outcome mismatch: err=%v report=%+v", err, r)
	}
	if r.Planned != 4 || r.OK != 4 || r.Unsent != 0 || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 ||
		beats != [2]int{0, 0} {
		t.Fatalf("dual-ready select cancel counts mismatch: beats=%v report=%+v", beats, r)
	}
}

func TestSmokeCancelAtBeat(t *testing.T) {
	t.Parallel()
	t.Run("before_loop", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, runCancelBeforeLoop)
	})
	t.Run("mid_confirm", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, runCancelMidConfirm)
	})
	t.Run("select_dual_ready", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, runCancelSelectDualReady)
	})
}

func TestSmokeAckAtConfirmDeadline(t *testing.T) {
	t.Parallel()
	t.Run("witness_three_way", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			f := &fixture{t: t}
			reader, writer := io.Pipe()
			defer func() {
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			}()
			var output bytes.Buffer
			next := witness(reader, &output)
			var ackTimer *time.Timer
			defer func() {
				if ackTimer != nil {
					ackTimer.Stop()
				}
			}()
			confirm := func(v int) (<-chan int, error) {
				if v != f.step || v != f.acked+1 || f.reads != [2]int{v, v} {
					t.Fatal("missing view or out-of-order checkpoint")
				}
				c, err := next(v)
				if err != nil {
					return nil, err
				}
				ackTimer = time.AfterFunc(10*time.Second, func() {
					_, _ = fmt.Fprintf(writer, "ack %d\n", v)
				})
				return c, nil
			}
			var r report
			err := exercise(t.Context(), [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
			f.assertConfirmDeadlineTimeout(err, r)
		})
	})
	t.Run("direct_channel", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			f := &fixture{t: t}
			var ackTimer *time.Timer
			defer func() {
				if ackTimer != nil {
					ackTimer.Stop()
				}
			}()
			confirm := func(v int) (<-chan int, error) {
				c := make(chan int, 1)
				ackTimer = time.AfterFunc(10*time.Second, func() {
					c <- v
				})
				return c, nil
			}
			var r report
			err := exercise(t.Context(), [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
			f.assertConfirmDeadlineTimeout(err, r)
		})
	})
}

func TestSmokeTailWindowHeartbeatPastDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		wantDeadline := start.Add(10 * time.Second)
		called := 0
		p0 := hookPlayer{uid: aID, onHit: func(ctx context.Context) error {
			called++
			d, ok := ctx.Deadline()
			if !ok || !d.Equal(wantDeadline) || ctx.Err() != nil {
				t.Fatalf("expected tightened deadline %v, got %v (ok=%v err=%v)", wantDeadline, d, ok, ctx.Err())
			}
			time.Sleep(600 * time.Millisecond)
			return nil
		}}
		p1 := hookPlayer{uid: bID, onHit: func(context.Context) error {
			t.Fatal("unexpected second player beat")
			return nil
		}}
		r := report{Heartbeats: [2]int{2, 2}}
		s := smoke{
			players: [2]player{p0, p1},
			report:  &r,
			due:     [2]time.Time{start.Add(9500 * time.Millisecond), start.Add(12 * time.Second)},
		}
		err := s.confirm(t.Context(), func(int) (<-chan int, error) { return make(chan int), nil }, 1)
		assertBalanced(t, r)
		if !errors.Is(err, context.DeadlineExceeded) || called != 1 || r.Timeout != 1 ||
			r.OK != 0 || r.Errors != 0 || r.Rejected != 0 || r.Unsent != 0 || r.Planned != 1 || r.Confirmed != 0 {
			t.Fatalf("tail window mismatch: err=%v called=%d report=%+v", err, called, r)
		}
	})
}

func TestSmokeRequestAtExactDeadline(t *testing.T) {
	t.Parallel()
	t.Run("uncanceled_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			var r report
			r.plan(1)
			calls := 0
			ctx := uncanceledDeadlineContext{Context: t.Context(), deadline: now}
			err := r.request(ctx, "A.heartbeat", now, time.Time{}, func(context.Context) error {
				calls++
				return nil
			})
			assertBalanced(t, r)
			if !errors.Is(err, context.DeadlineExceeded) || calls != 0 ||
				r.Planned != 1 || r.Unsent != 1 || r.Timeout != 0 || r.OK != 0 || r.Errors != 0 || r.Rejected != 0 {
				t.Fatalf("exact deadline request mismatch: err=%v calls=%d report=%+v", err, calls, r)
			}
		})
	})
	t.Run("canceled_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			ctx, cancel := context.WithDeadline(t.Context(), now)
			defer cancel()
			var r report
			r.plan(1)
			calls := 0
			err := r.request(ctx, "A.heartbeat", now, time.Time{}, func(context.Context) error {
				calls++
				return nil
			})
			assertBalanced(t, r)
			if !errors.Is(err, context.DeadlineExceeded) || calls != 0 ||
				r.Planned != 1 || r.Unsent != 1 || r.Timeout != 0 || r.OK != 0 || r.Errors != 0 || r.Rejected != 0 {
				t.Fatalf("canceled deadline request mismatch: err=%v calls=%d report=%+v", err, calls, r)
			}
		})
	})
}

func (f *fixture) assertFullSmokeOK(err error, r report) {
	f.t.Helper()
	assertBalanced(f.t, r)
	if err != nil || f.step != 5 || f.lists != 2 || f.acked != 5 || r.Confirmed != 5 {
		f.t.Fatalf("ack at beat before deadline failed: err=%v step=%d report=%+v", err, f.step, r)
	}
	if r.Unsent != 0 || r.Timeout != 0 || r.Errors != 0 || r.Rejected != 0 || r.OK != r.Planned || r.OK < 21 {
		f.t.Fatalf("ack at beat before deadline counts mismatch: %+v", r)
	}
	f.verifyBeats()
}

func runAckAtBeatWitnessPipe(t *testing.T) {
	f := &fixture{t: t}
	reader, writer := io.Pipe()
	defer func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}()
	var output bytes.Buffer
	next := witness(reader, &output)
	confirm := func(v int) (<-chan int, error) {
		delay := 1200 * time.Millisecond
		if v == 1 {
			delay = time.Until(f.nextBeatDue())
		}
		return f.delayedCheckpoint(v, next, writer, delay)
	}
	var r report
	err := exercise(t.Context(), [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
	f.assertFullSmokeOK(err, r)
	f.assertCheckpointEvents(&output)
}

func runAckAtBeatDirectChannel(t *testing.T) {
	f := &fixture{t: t}
	confirm := func(v int) (<-chan int, error) {
		if v != f.step || v != f.acked+1 || f.reads != [2]int{v, v} {
			t.Fatal("missing view or out-of-order checkpoint")
		}
		delay := 1200 * time.Millisecond
		if v == 1 {
			delay = time.Until(f.nextBeatDue())
		}
		c := make(chan int, 1)
		time.AfterFunc(delay, func() {
			f.acked = v
			c <- v
		})
		return c, nil
	}
	var r report
	err := exercise(t.Context(), [2]player{actor{f, 0}, actor{f, 1}}, roomID, 4, confirm, &r)
	f.assertFullSmokeOK(err, r)
}

func TestSmokeAckAtBeatBeforeDeadline(t *testing.T) {
	t.Parallel()
	t.Run("witness_pipe", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, runAckAtBeatWitnessPipe)
	})
	t.Run("direct_channel", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, runAckAtBeatDirectChannel)
	})
}
