package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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
}

func TestHoldDuration(t *testing.T) {
	const key = "PANTHEON_BENCH_HOLD"
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal("cannot isolate default hold")
	}
	for _, tc := range []struct {
		mode     string
		duration time.Duration
	}{{"unset", 10 * time.Minute}, {"round", 30 * time.Minute}, {"soak", 25 * time.Hour}} {
		if tc.mode != "unset" {
			t.Setenv(key, tc.mode)
		}
		for _, elapsed := range []time.Duration{time.Second, tc.duration} {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if elapsed < tc.duration {
					time.AfterFunc(elapsed, cancel)
				}
				var output bytes.Buffer
				start := time.Now()
				code := execute(ctx, []string{"/server", "hold"}, nil, &output)
				if code != 0 || output.Len() != 0 || time.Since(start) != elapsed {
					t.Errorf("%s hold: exit %d after %s, want silent exit 0 after %s", tc.mode, code, time.Since(start), elapsed)
				}
			})
		}
	}
}

func TestHoldRejectsInvalidMode(t *testing.T) {
	for _, mode := range []string{"", "ROUND", "round ", " soak", "soak\n", "30m", "25h", "default"} {
		t.Setenv("PANTHEON_BENCH_HOLD", mode)
		synctest.Test(t, func(t *testing.T) {
			var output bytes.Buffer
			start := time.Now()
			code := execute(t.Context(), []string{"/server", "hold"}, nil, &output)
			if code != 3 || output.Len() != 0 || time.Since(start) != 0 {
				t.Errorf("invalid hold: exit %d after %s", code, time.Since(start))
			}
		})
	}
	t.Setenv("PANTHEON_BENCH_HOLD", "invalid")
	var out bytes.Buffer
	code := execute(t.Context(), []string{"/server", "seed"}, io.NopCloser(strings.NewReader("")), &out)
	if code != 3 || out.String() != "{\"result\":\"not_run\"}\n" {
		t.Fatal("hold mode affected seed dispatch")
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

func TestObservedEntrypoints(t *testing.T) {
	t.Parallel()
	for _, cmd := range []string{"-prepare-observed", "-load-observed"} {
		argv := []string{"/server", cmd, "-run", "1234567890abcdef1234567890abcdef"}
		if cmd == "-load-observed" {
			argv = append(argv, "-index", "0")
		}
		in, send := io.Pipe()
		recv, out := io.Pipe()
		t.Cleanup(func() { _ = recv.Close(); _ = send.Close() })
		done := make(chan int, 1)
		go func() { done <- execute(t.Context(), argv, in, out); _ = out.Close() }()
		var q struct {
			V, Seq int
			Op     string
		}
		if json.NewDecoder(recv).Decode(&q) != nil || q.V != 3 || q.Seq != 1 || q.Op != "clock" {
			t.Fatal("wrong initial frame")
		}
		_ = send.Close()
		if _, err := io.Copy(io.Discard, recv); err != nil || <-done == 0 {
			t.Fatal("early EOF accepted")
		}
	}
}
