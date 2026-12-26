package prepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/workload"
	"google.golang.org/protobuf/proto"
)

const first = math.MaxInt64 - 257
const marker = "PRIVATE-REPLY"

func plan(t *testing.T, profile workload.Profile, gates int) *workload.Plan {
	t.Helper()
	p, err := workload.New(workload.Config{Profile: profile, Readers: 8, Gates: gates, Protocol: workload.Mixed, Seed: 37, FirstRoom: first})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type trial struct {
	t                   *testing.T
	rooms               []workload.Room
	fault               string
	index, confirmed    int
	calls               []string
	lastOpen, lastLogin time.Time
	createdAt           int64
	cancel              context.CancelFunc
}

type owner struct {
	*trial
	id, uid, created int64
}

func (f *trial) open(ctx context.Context, name string) (int64, session, error) {
	f.calls = append(f.calls, "open")
	if ctx.Err() != nil || f.index != f.confirmed || f.index >= len(f.rooms) {
		f.t.Fatal("opened without prior confirmation")
	}
	r := f.rooms[f.index]
	if name != r.Owner || name != fmt.Sprintf("p1%013x", r.ID-first) {
		f.t.Fatal("wrong logical owner")
	}
	if time.Since(f.lastOpen) < 50*time.Millisecond {
		f.t.Fatal("registration burst")
	}
	f.lastOpen = time.Now()
	f.index++
	uid := int64(1<<55) + int64(f.index)
	switch f.fault {
	case "account":
		return 0, nil, &client.AccountError{Step: "refresh", Err: fmt.Errorf("%s: %w", marker, client.ErrTransport)}
	case "connect":
		return uid, nil, errors.New(marker)
	case "duplicate":
		uid = 1<<55 + 1
	case "zero":
		uid = 0
	case "slow":
		if f.index == 1 {
			time.Sleep(160 * time.Millisecond)
		}
	}
	s := &owner{trial: f, id: r.ID, uid: uid}
	if f.fault == "identity" {
		s.uid++
	}
	return uid, s, nil
}

func (s *owner) UID() int64 { return s.uid }

func (s *owner) Login(ctx context.Context, reconnect bool) error {
	s.calls = append(s.calls, "login")
	if reconnect || ctx.Err() != nil || time.Since(s.lastLogin) < 50*time.Millisecond {
		s.t.Fatal("bad first login or login burst")
	}
	s.lastLogin = time.Now()
	if s.fault == "login" {
		return client.ErrRejected
	}
	if s.fault == "cancel" {
		s.cancel()
	}
	return nil
}

func (s *owner) view() *msg.RoomProto {
	user := &msg.UserBasicProto{Id: strconv.FormatInt(s.uid, 10)}
	return &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: s.id, RoomType: 4, Creator: user, CreatedAt: s.created}, Members: map[int64]*msg.RoomMemberProto{s.uid: {User: user, JoinedAt: s.created}}}
}

func (s *owner) Room(ctx context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	if ctx.Err() != nil || id != s.id {
		s.t.Fatal("canceled or misrouted request")
	}
	switch op {
	case seq.RoomSeq_CreateRoom:
		s.calls = append(s.calls, "create")
		if !proto.Equal(in, &msg.CSCreateRoom{RoomType: 4}) {
			s.t.Fatal("wrong create")
		}
		s.created = time.Now().Unix()
		s.createdAt = s.created
		if s.fault == "stale" {
			s.created -= 60
		}
		r := out.(*msg.SCCreateRoom)
		r.Code = msg.SCCreateRoom_Succeeded
		r.Room = s.view()
		switch s.fault {
		case "unknown":
			return client.ErrOutcomeUnknown
		case "no create code":
			r.Code = msg.SCCreateRoom_ErrUnspecified
		case "lost":
			return client.ErrTransport
		case "rejected":
			r.Code = msg.SCCreateRoom_ErrAlreadyInRoom
		case "wrong room":
			r.Room.Basic.Id--
		case "owner":
			r.Room.Basic.Creator.Id = "1"
		case "empty":
			r.Room = nil
		}
	case seq.RoomSeq_RoomDetail:
		s.calls = append(s.calls, "detail")
		if !proto.Equal(in, &msg.CSRoomDetail{RoomId: id}) {
			s.t.Fatal("wrong detail")
		}
		r := out.(*msg.SCRoomDetail)
		r.Code = msg.SCRoomDetail_Succeeded
		r.Room = s.view()
		switch s.fault {
		case "busy":
			return client.ErrRoomReadBusy
		case "closed":
			r.Code = msg.SCRoomDetail_ErrRoomNotFound
		case "no detail code":
			r.Code = msg.SCRoomDetail_ErrUnspecified
		case "join":
			r.Room.Members[s.uid].JoinedAt++
		case "extra":
			r.Room.Members[2] = &msg.RoomMemberProto{}
		case "pending":
			r.Room.Requests = []int64{2}
		case "invite":
			r.Room.Invitees = []int64{2}
		case "changed":
			r.Room.Basic.CreatedAt++
		}
	default:
		s.t.Fatal("unexpected room command")
	}
	return nil
}

func (s *owner) Close() error {
	s.calls = append(s.calls, "close")
	if s.fault == "close" {
		return errors.New(marker)
	}
	return nil
}

func (f *trial) witness(ctx context.Context, r workload.Room, uid int64) (Receipt, error) {
	if ctx.Err() != nil || f.calls[len(f.calls)-1] != "close" || r != f.rooms[f.confirmed] || uid != 1<<55+int64(f.index) {
		f.t.Fatal("incorrect evidence request")
	}
	f.calls = append(f.calls, "witness")
	got := Receipt{RoomID: r.ID, OwnerUID: uid, RoomType: 4, CreatedAt: f.createdAt, Version: 1, Open: true, SoleOwner: true, Directory: true}
	switch f.fault {
	case "missing":
		return Receipt{}, nil
	case "witness":
		return Receipt{}, errors.New(marker)
	case "wrong receipt":
		got.RoomID--
	case "wrong uid":
		got.OwnerUID++
	case "kind":
		got.RoomType++
	case "stamp":
		got.CreatedAt++
	case "version":
		got.Version++
	case "tombstone":
		got.Open = false
	case "members":
		got.SoleOwner = false
	case "directory":
		got.Directory = false
	case "cancel witness":
		f.cancel()
	}
	f.confirmed++
	return got, nil
}

func TestProfiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		profile  workload.Profile
		gates, n int
	}{
		{workload.G0, 1, 1}, {workload.G1, 1, 257}, {workload.H, 2, 3}, {workload.HSpread, 2, 3}, {workload.HBurst, 2, 3}, {workload.S, 4, 257}, {workload.SSkew, 2, 257},
	} {
		t.Run(string(tc.profile), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p := plan(t, tc.profile, tc.gates)
				f := &trial{t: t, rooms: p.Rooms(), fault: "slow"}
				b, err := newBatch(p, new(atomic.Bool), f.open)
				if err != nil {
					t.Fatal(err)
				}
				receipts, err := b.Run(t.Context(), f.witness)
				n := len(receipts)
				if err != nil || n != tc.n || f.confirmed != n || f.rooms[n-1].Kind != workload.Control || f.rooms[n-1].ID != math.MaxInt64 {
					t.Fatalf("incomplete fixtures: %d, %v", n, err)
				}
				f.checkReceipts(receipts)
				if time.Since(f.lastLogin) < 50*time.Millisecond {
					t.Fatal("no gap before visitor phase")
				}
				if _, err = b.Run(t.Context(), f.witness); err == nil || f.index != n {
					t.Fatal("second setup admitted")
				}
			})
		})
	}
}

func (f *trial) checkReceipts(receipts []Receipt) {
	f.t.Helper()
	steps := strings.Fields("open login create detail close witness")
	if len(f.calls) != len(steps)*len(receipts) {
		f.t.Fatal("unexpected operation count")
	}
	for i, r := range receipts {
		if r.RoomID != f.rooms[i].ID || r.OwnerUID != 1<<55+int64(i+1) || r.RoomType != 4 || r.CreatedAt <= 0 {
			f.t.Fatal("invalid visitor fixture")
		}
		if !slices.Equal(f.calls[i*len(steps):(i+1)*len(steps)], steps) {
			f.t.Fatal("wrong sequence")
		}
	}
}

func TestStop(t *testing.T) {
	t.Parallel()
	const early = "open login create close"
	const later = "open login create detail close"
	const all = later + " witness"
	for _, tc := range []struct {
		fault, calls, stage string
		cause               error
	}{
		{"account", "open", "refresh", client.ErrTransport}, {"connect", "open", "connect", client.ErrOutcomeUnknown},
		{"identity", "open close", "identity", client.ErrMismatch}, {"zero", "open close", "identity", client.ErrMismatch},
		{"duplicate", all + " open close", "identity", client.ErrMismatch},
		{"login", "open login close", "login", client.ErrRejected}, {"cancel", "open login close", "create", context.Canceled},
		{"unknown", early, "create", client.ErrOutcomeUnknown}, {"lost", early, "create", client.ErrTransport}, {"rejected", early, "create", client.ErrRejected},
		{"no create code", early, "create", client.ErrOutcomeUnknown}, {"no detail code", later, "detail", client.ErrOutcomeUnknown},
		{"wrong room", early, "create", client.ErrMismatch}, {"owner", early, "create", client.ErrMismatch}, {"stale", early, "create", client.ErrMismatch}, {"empty", early, "create", client.ErrMismatch},
		{"busy", later, "detail", client.ErrRejected}, {"closed", later, "detail", client.ErrMismatch}, {"join", later, "detail", client.ErrMismatch},
		{"extra", later, "detail", client.ErrMismatch}, {"pending", later, "detail", client.ErrMismatch}, {"invite", later, "detail", client.ErrMismatch},
		{"changed", later, "detail", client.ErrMismatch}, {"close", later, "close", client.ErrOutcomeUnknown},
		{"witness", all, "witness", client.ErrOutcomeUnknown}, {"cancel witness", all, "witness", context.Canceled},
		{"missing", all, "witness", client.ErrOutcomeUnknown}, {"wrong receipt", all, "witness", client.ErrMismatch}, {"wrong uid", all, "witness", client.ErrMismatch},
		{"stamp", all, "witness", client.ErrMismatch}, {"kind", all, "witness", client.ErrMismatch}, {"version", all, "witness", client.ErrMismatch},
		{"tombstone", all, "witness", client.ErrMismatch}, {"members", all, "witness", client.ErrMismatch}, {"directory", all, "witness", client.ErrMismatch},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()
			p := plan(t, workload.H, 2)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &trial{t: t, rooms: p.Rooms(), fault: tc.fault, cancel: cancel}
			b, err := newBatch(p, new(atomic.Bool), f.open)
			if err != nil {
				t.Fatal(err)
			}
			confirmed, err := b.Run(ctx, f.witness)
			n := len(confirmed)
			failure, ok := errors.AsType[*Failure](err)
			if !ok || failure.Stage != tc.stage || !errors.Is(err, tc.cause) || n != f.index-1 || strings.Join(f.calls, " ") != tc.calls {
				t.Fatalf("unexpected stop, count %d, calls %v", n, f.calls)
			}
			raw, e := json.Marshal(failure)
			if e != nil || strings.Contains(err.Error(), marker) || strings.Contains(string(raw), marker) || strings.Contains(string(raw), strconv.FormatInt(1<<55+1, 10)) {
				t.Fatal("unsafe evidence")
			}
			if _, err = b.Run(t.Context(), f.witness); err == nil || strings.Join(f.calls, " ") != tc.calls {
				t.Fatal("retry after failure")
			}
		})
	}
}

func TestPreconditions(t *testing.T) {
	t.Parallel()
	p := plan(t, workload.G0, 1)
	if _, err := New(p, nil); err == nil {
		t.Fatal("missing keys")
	}
	for _, bad := range []*workload.Plan{nil, {}} {
		if _, err := New(bad, &client.Credentials{}); err == nil {
			t.Fatal("invalid plan")
		}
	}
	f := &trial{t: t, rooms: p.Rooms()}
	b, err := newBatch(p, new(atomic.Bool), f.open)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Run(t.Context(), nil); err == nil || f.index != 0 {
		t.Fatal("missing witness admitted")
	}
}

func TestControlRequiresItsOwnReceipt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := plan(t, workload.H, 2)
		f := &trial{t: t, rooms: p.Rooms()}
		b, err := newBatch(p, new(atomic.Bool), f.open)
		if err != nil {
			t.Fatal(err)
		}
		var cold Receipt
		got, err := b.Run(t.Context(), func(ctx context.Context, r workload.Room, uid int64) (Receipt, error) {
			if r.Kind == workload.Control {
				return cold, nil
			}
			rec, e := f.witness(ctx, r, uid)
			cold = rec
			return rec, e
		})
		if !errors.Is(err, client.ErrMismatch) || len(got) != 2 || got[1] != cold || f.index != 3 {
			t.Fatal("stale cold receipt confirmed the control room")
		}
	})
}

func TestExclusiveOwnerPhase(t *testing.T) {
	t.Parallel()
	p := plan(t, workload.G0, 1)
	f := &trial{t: t, rooms: p.Rooms()}
	active := new(atomic.Bool)
	b, err := newBatch(p, active, f.open)
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	other, err := newBatch(p, active, func(context.Context, string) (int64, session, error) {
		attempts.Add(1)
		return 0, nil, errors.New("unexpected registration")
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Run(t.Context(), func(ctx context.Context, r workload.Room, uid int64) (Receipt, error) {
		done := make(chan error, 2)
		for _, batch := range []*Batch{b, other} {
			go func() { _, e := batch.Run(ctx, f.witness); done <- e }()
		}
		for range 2 {
			if <-done == nil {
				t.Fatal("parallel setup admitted")
			}
		}
		return f.witness(ctx, r, uid)
	})
	if err != nil || attempts.Load() != 0 || active.Load() {
		t.Fatal("overlapping account registration or stalled owner phase")
	}
}
