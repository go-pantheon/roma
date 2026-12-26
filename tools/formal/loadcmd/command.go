// Package loadcmd runs one private controller session for setup or one
// visitor partition. The controller owns the run ledger and both pipes.
package loadcmd

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"

	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/prepare"
	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

type dependencies struct {
	keys    func() (*client.Credentials, error)
	prepare func(context.Context, *workload.Plan, *client.Credentials, prepare.Witness) ([]prepare.Receipt, error)
	load    func(context.Context, generator.Config, *client.Credentials, generator.Hooks) (generator.Report, error)
}

func Execute(ctx context.Context, args []string, in io.ReadCloser, out io.Writer) int {
	return execute(ctx, args, in, out, dependencies{
		keys: client.LoadCredentials,
		prepare: func(ctx context.Context, plan *workload.Plan, keys *client.Credentials, w prepare.Witness) ([]prepare.Receipt, error) {
			b, err := prepare.New(plan, keys)
			if err != nil {
				return nil, err
			}
			return b.Run(ctx, w)
		},
		load: generator.Run,
	})
}

func parse(args []string) (header, bool) {
	var h header
	if len(args) < 3 || args[1] != "-run" || len(args[2]) != 32 || strings.ToLower(args[2]) != args[2] {
		return h, false
	}
	var id [16]byte
	if _, err := hex.Decode(id[:], []byte(args[2])); err != nil || id == [16]byte{} {
		return h, false
	}
	h = header{V: 2, Run: args[2], Driver: -1}
	if args[0] == "-prepare-observed" && len(args) == 3 {
		h.V = 3
		return h, true
	}
	if args[0] == "-load-observed" && len(args) == 5 && args[3] == "-index" && args[4] == "0" {
		h.V, h.Driver = 3, 0
		return h, true
	}
	if len(args) == 3 && args[0] == "-prepare" {
		return h, true
	}
	if len(args) != 5 || args[0] != "-load" || args[3] != "-index" || (args[4] != "0" && args[4] != "1") {
		return h, false
	}
	h.Driver = int(args[4][0] - '0')
	return h, true
}

type summary struct {
	Rooms      int              `json:"rooms"`
	Logged     int              `json:"logged"`
	Closed     int              `json:"closed"`
	Tail       int              `json:"tail"`
	TailOK     int              `json:"tail_ok"`
	SetupBeats int              `json:"setup_beats"`
	Sealed     int              `json:"sealed"`
	Failed     int              `json:"failed"`
	Warm       generator.Counts `json:"warm"`
	Measured   generator.Counts `json:"measured"`
}

type result struct {
	Failure *generator.Point `json:"failure"`
	Result  string           `json:"result"`
	Stage   string           `json:"stage"`
	summary
}

type job struct {
	*pipe
	dependencies
	result
}

func execute(ctx context.Context, args []string, in io.ReadCloser, out io.Writer, d dependencies) int {
	h, ok := parse(args)
	if !ok {
		return 3
	}
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	p := &pipe{header: h, out: out, expect: make(chan bool, 1), lines: make(chan []byte), stop: stop}
	go p.read(live, in)
	j := job{pipe: p, dependencies: d}
	var err error
	if h.Driver == -1 {
		err = j.setup(live)
	} else {
		err = j.generate(live)
	}
	if cause := context.Cause(live); cause != nil {
		err = errors.Join(err, cause)
	}
	// Release a controller still writing an oversized or unsolicited reply
	// before sending the terminal frame on the opposite pipe.
	go func() { _ = in.Close() }()
	var code int
	j.Result, code = j.outcome(err)
	report, cancel := context.WithTimeout(context.WithoutCancel(ctx), exchangeLimit)
	defer cancel()
	if p.write(report, "result", j.result) != nil && code == 0 {
		return 2
	}
	return code
}

func (j *job) outcome(err error) (string, int) {
	switch {
	case err == nil && j.Driver == -1:
		return "PREPARED", 0
	case err == nil:
		return "CLIENT_OK", 0
	case errors.Is(err, errProtocol), errors.Is(err, client.ErrMismatch), errors.Is(err, client.ErrRejected),
		errors.Is(err, generator.ErrLate), errors.Is(err, generator.ErrThreshold), errors.Is(err, generator.ErrIdentity), errors.Is(err, windows.ErrEvidence):
		return "FAIL", 1
	case j.Stage == "credentials":
		return "not_run", 3
	default:
		return "PENDING", 2
	}
}

func (j *job) credentials(ctx context.Context) (*client.Credentials, error) {
	if ctx.Err() != nil {
		return nil, errPipe
	}
	j.Stage = "credentials"
	keys, err := j.keys()
	if keys == nil || err != nil {
		return nil, errors.New("missing credentials")
	}
	return keys, nil
}

func (j *job) newPlan(c workload.Config) (*workload.Plan, error) {
	if c.Readers > maxReaders || j.V == 3 && c != (workload.Config{Profile: workload.G1, Readers: 256, Gates: 1, Protocol: workload.Mixed, Seed: 0x5031304731, FirstRoom: 1 << 40}) {
		return nil, errProtocol
	}
	p, err := workload.New(c)
	if err != nil {
		return nil, errProtocol
	}
	return p, nil
}
