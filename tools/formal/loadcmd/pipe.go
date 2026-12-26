package loadcmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"time"
)

const (
	maxLine       = 8 << 20
	maxReaders    = 16_384
	exchangeLimit = 30 * time.Second
)

var (
	errProtocol = errors.New("invalid controller evidence")
	errPipe     = errors.New("unconfirmed controller exchange")
)

type header struct {
	V      int    `json:"v"`
	Run    string `json:"run"`
	Driver int    `json:"driver"`
	Seq    int    `json:"seq"`
	Op     string `json:"op"`
	Tag    string `json:"tag"`
}

type frame[T any] struct {
	header
	Data T `json:"data"`
}

// Bound expansion into Go slices as well as bytes. Even a full roster
// needs only a few hundred additional rows for per-second counters.
func bounded(raw []byte) bool {
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	remaining := int64(maxReaders + 1024)
	for {
		depth := d.StackDepth()
		if depth > 12 {
			return false
		}
		if d.PeekKind() == ']' {
			_, n := d.StackIndex(depth)
			remaining -= n
			if remaining < 0 {
				return false
			}
		}
		if _, err := d.ReadToken(); err != nil {
			return errors.Is(err, io.EOF)
		}
	}
}

// Match the complete typed shape, including zero-valued required fields.
// Reordering objects preserves integer precision, including Unix nanoseconds.
func decode(raw jsontext.Value, target any) bool {
	if !bounded(raw) || jsonv2.Unmarshal(raw, target, jsonv2.RejectUnknownMembers(true), json.FormatDurationAsNano(true)) != nil {
		return false
	}
	encoded, err := json.Marshal(target)
	if err != nil {
		return false
	}
	want := jsontext.Value(encoded)
	order := jsontext.ReorderRawObjects(true)
	return raw.Format(order) == nil && want.Format(order) == nil && bytes.Equal(raw, want)
}

type pipe struct {
	receivedNS int64
	header
	out    io.Writer
	expect chan bool
	lines  chan []byte
	stop   context.CancelCauseFunc
	broken bool
	tags   map[string]bool
}

// Keep watching stdin even between windows. Loss of the controller must
// cancel active readers immediately, without waiting for the next publish.
func (p *pipe) read(ctx context.Context, input io.Reader) {
	r := bufio.NewReaderSize(input, maxLine)
	for {
		raw, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				p.stop(errProtocol)
			} else {
				p.stop(errPipe)
			}
			return
		}
		// No next request has been issued yet. A second line in this
		// read must not release the first operation.
		if r.Buffered() != 0 {
			p.stop(errProtocol)
			return
		}
		var last bool
		select {
		case last = <-p.expect:
		default:
			p.stop(errProtocol)
			return
		}
		if last {
			if _, err = r.ReadByte(); !errors.Is(err, io.EOF) {
				p.stop(errProtocol)
				return
			}
		}
		select {
		case p.lines <- bytes.Clone(raw):
		case <-ctx.Done():
			return
		}
		if last {
			return
		}
	}
}

func (p *pipe) write(ctx context.Context, op string, data any) error {
	if p.broken || ctx.Err() != nil {
		return errPipe
	}
	p.Seq++
	p.Op = op
	p.Tag = rand.Text()
	if p.V == 3 {
		if p.tags == nil {
			p.tags = make(map[string]bool)
		}
		if p.tags[p.Tag] {
			return errProtocol
		}
		p.tags[p.Tag] = true
	}
	line, err := json.Marshal(frame[any]{header: p.header, Data: data})
	if err != nil || len(line) >= maxLine {
		p.Seq--
		return errProtocol
	}
	line = append(line, '\n')
	// A fast negative reply can cancel ctx before Write returns. Keep
	// stdout available for the terminal result until the I/O deadline.
	deadline, _ := ctx.Deadline()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	done := make(chan bool, 1)
	go func() {
		n, err := p.out.Write(line)
		done <- err == nil && n == len(line)
	}()
	select {
	case ok := <-done:
		if ok {
			return nil
		}
	case <-timer.C:
		if c, ok := p.out.(io.Closer); ok {
			go func() { _ = c.Close() }()
		}
	}
	p.broken = true
	return errPipe
}

func exchange[T any](ctx context.Context, p *pipe, op string, data any) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeLimit)
	defer cancel()
	var empty T
	select {
	case p.expect <- op == "finish":
	case <-ctx.Done():
		return empty, errPipe
	}
	if err := p.write(ctx, op, data); err != nil {
		p.stop(err)
		return empty, err
	}
	select {
	case <-ctx.Done():
		p.stop(errPipe)
		return empty, errPipe
	case raw := <-p.lines:
		if p.V == 3 && op == "clock" && p.Seq <= 3 {
			p.receivedNS = time.Now().UnixNano()
		}
		var m frame[T]
		if !decode(raw, &m) || m.header != p.header {
			p.stop(errProtocol)
			return empty, errProtocol
		}
		if ctx.Err() != nil {
			return empty, errPipe
		}
		return m.Data, nil
	}
}
