package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/tools/formal/client"
)

func TestHold(t *testing.T) {
	t.Parallel()
	for _, argv := range [][]string{{"server", "hold"}, {"/server", "-hold"}, {"/server", "hold", "extra"}, {"/server", "hold", "-room-id", "1"}} {
		if isHold(argv) {
			t.Fatal("hold requires exactly /server hold")
		}
	}
	for _, duration := range []time.Duration{time.Second, 10 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if duration < 10*time.Minute {
				time.AfterFunc(duration, cancel)
			}
			var output bytes.Buffer
			start := time.Now()
			if code := execute(ctx, []string{"/server", "hold"}, nil, &output); code != 0 || output.Len() != 0 || time.Since(start) != duration {
				t.Fatal("hold must be silent and exit normally on cancellation or timeout")
			}
		})
	}
}

func TestUIDEvent(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	if announce(&output, aID, aID) == nil || announce(&output, 0, bID) == nil || output.Len() != 0 {
		t.Fatal("unconfirmed pair emitted")
	}
	if err := announce(&output, aID, bID); err != nil {
		t.Fatal("UID event failed")
	}
	next := witness(strings.NewReader("ack 1\n"), &output)
	ack, err := next(1)
	if err != nil || <-ack != 1 || output.String() != "{\"uids\":[18014398509481985,18014398509481986]}\n{\"checkpoint\":1}\n" {
		t.Fatal("wrong UID event order, precision or fields")
	}
}

func TestJobInputs(t *testing.T) {
	t.Parallel()
	args := []string{"-room-id", "36028797018963977", "-room-type", "4", "-server-id", "7", "-color", "blue"}
	cfg, ok := parse(args)
	if !ok || cfg.roomID != roomID || cfg.kind != 4 || cfg.serverID != 7 || cfg.color != "blue" {
		t.Fatal("invalid registration parameters")
	}
	for _, extra := range [][]string{{"-account", "other"}, {"-origin", "*"}, {"-room-id", "0"}, {"-room-id", "9223372036854775808"}, {"-server-id", "-1"}, {"-room-type", "0"}, {"-color", ""}, {"unexpected"}} {
		if _, ok := parse(append(args, extra...)); ok {
			t.Fatal("admitted unsafe arguments")
		}
	}
}

func TestWitness(t *testing.T) {
	t.Parallel()
	var events bytes.Buffer
	next := witness(strings.NewReader("ack 1\nack 3\n"), &events)
	ch, err := next(1)
	if err != nil || <-ch != 1 || events.String() != "{\"checkpoint\":1}\n" {
		t.Fatal("missing checkpoint")
	}
	ch, err = next(2)
	if err != nil || <-ch == 2 {
		t.Fatal("out-of-order acknowledgment admitted")
	}
	ch, err = next(3)
	if err != nil {
		t.Fatal("checkpoint output")
	}
	if _, open := <-ch; open {
		t.Fatal("EOF admitted")
	}
}

func TestExit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		result string
		code   int
	}{
		{nil, "CLIENT_OK", 0},
		{errors.Join(client.ErrTransport, client.ErrMismatch), "FAIL", 1},
		{client.ErrRejected, "FAIL", 1},
		{context.DeadlineExceeded, "PENDING", 2},
		{client.ErrTransport, "PENDING", 2},
		{errNotReady, "not_run", 3},
	} {
		result, code := outcome(tc.err)
		if code != tc.code || result != tc.result {
			t.Fatalf("wrong exit %d, %s", code, result)
		}
	}
}

func TestAccountReceipt(t *testing.T) {
	t.Parallel()
	for _, actor := range []string{"A.account", "B.account"} {
		for _, step := range []string{"register", "login", "refresh", "token"} {
			t.Run(actor+"."+step, func(t *testing.T) {
				t.Parallel()
				for _, tc := range []struct {
					cause  error
					result string
					code   int
				}{
					{client.ErrTransport, "PENDING", 2},
					{context.DeadlineExceeded, "PENDING", 2},
					{client.ErrRejected, "FAIL", 1},
					{client.ErrMismatch, "FAIL", 1},
				} {
					var output bytes.Buffer
					err := &client.AccountError{Step: step, Err: errors.Join(tc.cause, errors.New("PRIVATE-RESPONSE"))}
					code := (report{Stage: actor}).write(&output, err)
					var got report
					if code != tc.code || json.Unmarshal(output.Bytes(), &got) != nil || got.Result != tc.result ||
						got.Stage != actor+"."+step || strings.Contains(output.String(), "PRIVATE-RESPONSE") {
						t.Fatal("wrong or unsanitized account receipt")
					}
				}
			})
		}
	}
}

func TestAccountReceiptIgnoresUnrecognizedStep(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	err := &client.AccountError{Step: "PRIVATE-RESPONSE", Err: client.ErrTransport}
	code := (report{Stage: "B.account"}).write(&output, err)
	var got report
	if code != 2 || json.Unmarshal(output.Bytes(), &got) != nil || got.Stage != "B.account" ||
		got.Result != "PENDING" || strings.Contains(output.String(), "PRIVATE-RESPONSE") {
		t.Fatal("unexpected step exposed in receipt")
	}
}
