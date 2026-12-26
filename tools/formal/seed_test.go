package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"google.golang.org/protobuf/proto"
)

func TestSeedDispatch(t *testing.T) {
	t.Parallel()
	argv := []string{"/server", "seed", "-room-id", "0", "-room-type", "4", "-server-id", "1", "-color", "local"}
	var output bytes.Buffer
	code := execute(t.Context(), argv, io.NopCloser(strings.NewReader("")), &output)
	if code != 3 || output.String() != "{\"result\":\"not_run\"}\n" {
		t.Fatalf("invalid seed command used the wrong protocol, exit %d", code)
	}
}

func TestSeedParameters(t *testing.T) {
	t.Parallel()
	for _, args := range []string{
		"", "-room-id 1", "-room-id -1 -room-type 4 -server-id 1 -color local",
		"-room-id 9223372036854775808 -room-type 4 -server-id 1 -color local",
		"-room-id 010 -room-type 4 -server-id 1 -color local",
		"-room-id 1 -room-type 3 -server-id 1 -color local",
		"-room-id 1 -room-type 4 -server-id 2 -color local",
		"-room-id 1 -room-type 4 -server-id 1 -color blue",
		"-room-id 1 -room-type 4 -server-id 1 -color local -room-id 2",
		"-room-id 1 -room-type 3 -room-type=4 -server-id=1 -color local",
		"-room-id 1 -room-type 4 -server-id 1 -color local -gate other",
	} {
		var output bytes.Buffer
		code := executeSeed(t.Context(), strings.Fields(args), &output, func(context.Context, config) (seedSession, error) {
			t.Fatal("opened account with invalid parameters")
			return nil, nil
		})
		if code != 3 || output.String() != "{\"result\":\"not_run\"}\n" {
			t.Fatal("invalid parameters must fail before registration")
		}
	}
}

type seedPeer struct {
	t       *testing.T
	fault   string
	calls   []string
	output  bytes.Buffer
	created int64
	cancel  context.CancelFunc
}

func (p *seedPeer) open(_ context.Context, cfg config) (seedSession, error) {
	p.calls = append(p.calls, "open")
	if cfg != (config{roomID: roomID, kind: 4, serverID: 1, color: "local"}) {
		p.t.Fatal("wrong seed configuration")
	}
	if p.fault == "open" {
		return nil, errors.New("private account error")
	}
	return p, nil
}

func (p *seedPeer) UID() int64 {
	if p.fault == "uid" {
		return 0
	}
	return aID
}

func (p *seedPeer) Login(_ context.Context, reconnect bool) error {
	p.calls = append(p.calls, "login")
	if reconnect {
		p.t.Fatal("seed must use a fresh login")
	}
	if p.fault == "login" {
		return client.ErrRejected
	}
	if p.fault == "cancel" {
		p.cancel()
	}
	return nil
}

func (p *seedPeer) Room(_ context.Context, id int64, op seq.RoomSeq, in, out proto.Message) error {
	if id != roomID {
		p.t.Fatal("wrong seed route")
	}
	switch op {
	case seq.RoomSeq_CreateRoom:
		p.calls = append(p.calls, "create")
		if !proto.Equal(in, &msg.CSCreateRoom{RoomType: 4}) {
			p.t.Fatal("wrong create payload")
		}
		p.created = time.Now().Unix()
		if p.fault == "stale" {
			p.created -= 60
		}
		reply := out.(*msg.SCCreateRoom)
		reply.Code = msg.SCCreateRoom_Succeeded
		reply.Room = p.view()
		switch p.fault {
		case "unknown":
			return client.ErrOutcomeUnknown
		case "lost":
			return client.ErrTransport
		case "rejected":
			reply.Code = msg.SCCreateRoom_ErrAlreadyInRoom
		case "empty":
			reply.Room = nil
		}
	case seq.RoomSeq_RoomDetail:
		p.calls = append(p.calls, "detail")
		if !proto.Equal(in, &msg.CSRoomDetail{RoomId: roomID}) {
			p.t.Fatal("wrong detail payload")
		}
		reply := out.(*msg.SCRoomDetail)
		reply.Code = msg.SCRoomDetail_Succeeded
		reply.Room = p.view()
		switch p.fault {
		case "closed":
			reply.Code = msg.SCRoomDetail_ErrRoomNotFound
		case "drift":
			reply.Room.Basic.CreatedAt++
			reply.Room.Members[aID].JoinedAt++
		case "timeout":
			return context.DeadlineExceeded
		}
	default:
		p.t.Fatal("unexpected room operation")
	}
	return nil
}

func (p *seedPeer) view() *msg.RoomProto {
	r := (&fixture{step: 1, created: p.created}).view(0)
	switch p.fault {
	case "room":
		r.Basic.Id++
	case "kind":
		r.Basic.RoomType++
	case "owner":
		r.Basic.Creator = user(bID)
	case "member":
		r.Members[aID].User = user(bID)
	case "joined":
		r.Members[aID].JoinedAt++
	case "visitor":
		r.Members = nil
	case "extra":
		r.Members[bID] = &msg.RoomMemberProto{User: user(bID), JoinedAt: p.created}
	case "request":
		r.Requests = []int64{bID}
	case "invite":
		r.Invitees = []int64{bID}
	}
	return r
}

func (p *seedPeer) Close() error {
	p.calls = append(p.calls, "close")
	if p.output.Len() != 0 {
		p.t.Fatal("premature seed receipt")
	}
	if p.fault == "close" {
		return errors.New("private connection error")
	}
	return nil
}

func seedArgs() []string {
	return []string{"-room-id", "36028797018963977", "-room-type", "4", "-server-id", "1", "-color", "local"}
}

func TestSeedOnce(t *testing.T) {
	t.Parallel()
	const (
		full    = "open login create detail close"
		stop    = "open login create close"
		ok      = "{\"result\":\"SEEDED\",\"room\":36028797018963977,\"owner\":18014398509481985}\n"
		fail    = "{\"result\":\"FAIL\"}\n"
		pending = "{\"result\":\"PENDING\"}\n"
	)
	for _, tc := range []struct {
		fault, calls, receipt string
		code                  int
	}{
		{"success", full, ok, 0},
		{"open", "open", pending, 2},
		{"uid", "open close", fail, 1},
		{"login", "open login close", fail, 1},
		{"cancel", "open login close", pending, 2},
		{"unknown", stop, pending, 2},
		{"lost", stop, pending, 2},
		{"rejected", stop, fail, 1},
		{"empty", stop, fail, 1},
		{"stale", stop, fail, 1},
		{"room", stop, fail, 1},
		{"kind", stop, fail, 1},
		{"owner", stop, fail, 1},
		{"member", stop, fail, 1},
		{"joined", stop, fail, 1},
		{"visitor", stop, fail, 1},
		{"extra", stop, fail, 1},
		{"request", stop, fail, 1},
		{"invite", stop, fail, 1},
		{"closed", full, fail, 1},
		{"drift", full, fail, 1},
		{"timeout", full, pending, 2},
		{"close", full, pending, 2},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &seedPeer{t: t, fault: tc.fault, cancel: cancel}
			code := executeSeed(ctx, seedArgs(), &p.output, p.open)
			if strings.Join(p.calls, " ") != tc.calls || code != tc.code || p.output.String() != tc.receipt {
				t.Fatalf("wrong seed sequence, exit or receipt, calls %v, exit %d", p.calls, code)
			}
		})
	}
}

type brokenOutput struct{ writes int }

func (w *brokenOutput) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestSeedLostReceipt(t *testing.T) {
	t.Parallel()
	p := &seedPeer{t: t}
	var output brokenOutput
	code := executeSeed(t.Context(), seedArgs(), &output, p.open)
	if code != 2 || output.writes != 1 || strings.Join(p.calls, " ") != "open login create detail close" {
		t.Fatal("lost receipt must stay pending without retry")
	}
}
