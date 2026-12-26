// Command formal seeds a control room or runs one two-gateway smoke job.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/loadcmd"
)

type config struct {
	roomID, kind, serverID int64
	color                  string
}

func parse(args []string) (config, bool) {
	var c config
	f := flag.NewFlagSet("formal", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Int64Var(&c.roomID, "room-id", 0, "registered room")
	f.Int64Var(&c.kind, "room-type", 0, "room type")
	f.Int64Var(&c.serverID, "server-id", 0, "handshake server ID")
	f.StringVar(&c.color, "color", "", "exercise color")
	ok := f.Parse(args) == nil && f.NArg() == 0 && c.roomID > 0 && c.kind > 0 && c.serverID > 0 && c.color != "" && strings.TrimSpace(c.color) == c.color
	return c, ok
}

// The independent verifier checks storage and the control room before
// returning "ack N" on the job's stdin. There is only one outstanding read.
func witness(input io.Reader, output io.Writer) checkpoint {
	reader := bufio.NewReaderSize(input, 32)
	return func(v int) (<-chan int, error) {
		if _, err := fmt.Fprintf(output, "{\"checkpoint\":%d}\n", v); err != nil {
			return nil, client.ErrTransport
		}
		ack := make(chan int, 1)
		go func() {
			defer close(ack)
			line, err := reader.ReadSlice('\n')
			if err != nil {
				return
			}
			if string(line) != fmt.Sprintf("ack %d\n", v) {
				ack <- 0
				return
			}
			ack <- v
		}()
		return ack, nil
	}
}

var errNotReady = errors.New("missing job prerequisites")

func announce(output io.Writer, a, b int64) error {
	if a <= 0 || b <= 0 || a == b {
		return client.ErrMismatch
	}
	if _, err := fmt.Fprintf(output, "{\"uids\":[%d,%d]}\n", a, b); err != nil {
		return client.ErrTransport
	}
	return nil
}

func run(ctx context.Context, args []string, input io.Reader, output io.Writer, r *report) (err error) {
	r.Stage = "parameters"
	cfg, ok := parse(args)
	if !ok {
		return errNotReady
	}
	r.Stage = "credentials"
	keys, err := client.LoadCredentials()
	if err != nil {
		return errNotReady
	}
	var accounts [2]*client.Account
	for i := range accounts {
		r.Stage = []string{"A.account", "B.account"}[i]
		accounts[i], err = client.Register(ctx, cfg.color)
		if err != nil {
			return err
		}
	}
	if accounts[0].UID() == accounts[1].UID() {
		return client.ErrMismatch
	}
	var players [2]player
	var sessions [2]*client.Session
	defer func() {
		var closeErr error
		for i, s := range sessions {
			if s != nil {
				r.Pushes[i] = s.Pushes()
				closeErr = errors.Join(closeErr, s.Close())
			}
		}
		r.Disconnected = closeErr == nil
		err = errors.Join(err, closeErr)
	}()
	r.plan(2)
	for i, gate := range []client.Gate{client.GateA, client.GateB} {
		r.Stage = []string{"A.tcp", "B.ws"}[i]
		s, err := client.Connect(ctx, gate, accounts[i], keys, cfg.serverID)
		if err != nil {
			return err
		}
		sessions[i] = s
		players[i] = s
		if err = r.request(ctx, []string{"A.login", "B.login"}[i], time.Now(), time.Time{}, func(ctx context.Context) error {
			return s.Login(ctx, false)
		}); err != nil {
			return err
		}
	}
	r.Stage = "uids"
	if err = announce(output, players[0].UID(), players[1].UID()); err != nil {
		return err
	}
	if err = exercise(ctx, players, cfg.roomID, cfg.kind, witness(input, output), r); err != nil {
		return err
	}
	if r.Confirmed != 5 || r.Heartbeats[0] < 2 || r.Heartbeats[1] < 2 || r.OK != r.Planned {
		return client.ErrMismatch
	}
	r.Stage = "disconnect"
	return ctx.Err()
}

func outcome(err error) (string, int) {
	switch {
	case err == nil:
		return "CLIENT_OK", 0
	case errors.Is(err, client.ErrMismatch), errors.Is(err, client.ErrRejected):
		return "FAIL", 1
	case errors.Is(err, errNotReady):
		return "not_run", 3
	default:
		return "PENDING", 2
	}
}

func isHold(argv []string) bool {
	return len(argv) == 2 && argv[0] == "/server" && argv[1] == "hold"
}

func execute(ctx context.Context, argv []string, input io.ReadCloser, output io.Writer) int {
	if isHold(argv) {
		duration := 10 * time.Minute
		if mode, present := os.LookupEnv("PANTHEON_BENCH_HOLD"); present {
			switch mode {
			case "round":
				duration = 30 * time.Minute
			case "soak":
				duration = 25 * time.Hour
			default:
				return 3
			}
		}
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return 0
	}
	if len(argv) > 1 && (argv[1] == "-prepare" || argv[1] == "-load" || argv[1] == "-prepare-observed" || argv[1] == "-load-observed") {
		return loadcmd.Execute(ctx, argv[1:], input, output)
	}
	if len(argv) > 1 && argv[1] == "seed" {
		return executeSeed(ctx, argv[2:], output, openSeed)
	}
	start := time.Now()
	var r report
	err := run(ctx, argv[1:], input, output, &r)
	// Interrupt any outstanding checkpoint read on cancellation or timeout.
	_ = input.Close()
	r.ElapsedMS = time.Since(start).Milliseconds()
	return r.write(output, err)
}

func (r report) write(output io.Writer, err error) int {
	if failure, ok := errors.AsType[*client.AccountError](err); ok {
		switch failure.Step {
		case "register", "login", "refresh", "token":
			r.Stage += "." + failure.Step
		}
	}
	result, code := outcome(err)
	r.Result = result
	if json.NewEncoder(output).Encode(r) != nil && code == 0 {
		return 2
	}
	return code
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := execute(ctx, os.Args, os.Stdin, os.Stdout)
	stop()
	os.Exit(code)
}
