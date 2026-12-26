package ownership

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	"google.golang.org/protobuf/proto"
)

// Request is implemented by the two internal tunnel request messages.
type Request interface {
	proto.Message
	GetEnvelope() *bindingv1.Envelope
}

func TokenOf(e *bindingv1.Envelope) Token {
	return Token{Epoch: e.GetEpoch(), BootID: e.GetBootId(), ActivationID: e.GetActivationId()}
}

func Binding(uid int64, session string, t Token) *bindingv1.Envelope {
	return &bindingv1.Envelope{
		Bind: true, Uid: uid, Session: session,
		Epoch: t.Epoch, BootId: t.BootID, ActivationId: t.ActivationID,
	}
}

func Reply(e *bindingv1.Envelope) *bindingv1.Envelope {
	out := Binding(e.GetUid(), e.GetSession(), TokenOf(e))
	out.Bind = false
	out.CommandId = e.GetCommandId()
	return out
}

var (
	ErrDuplicate  = errors.New("command already accepted")
	ErrEnvelope   = errors.New("invalid internal envelope")
	ErrWindowFull = errors.New("command window at capacity")
)

const (
	maxLifetime = 30 * time.Second
	maxCommands = 8192
	maxIDBytes  = 128
)

type commandKey struct {
	session, id string
	uid         int64
}

type accepted struct {
	key   commandKey
	until int64
}

// Window belongs to one activation, including the time it is clean. Forgetting
// it earlier would permit an unexpired, already accepted command to run again.
type Window struct {
	mu        sync.Mutex
	seen      map[commandKey][sha256.Size]byte
	queue     []accepted
	watermark int64
}

// Accept runs on each complete transport frame, before assembly or execution.
// The digest detects input changes. Authentication comes from the trusted
// server stream and its prior binding, never from a client-supplied digest.
func (w *Window) Accept(in Request, binding *bindingv1.Envelope) error {
	if in == nil || binding == nil || !binding.Bind || binding.Uid <= 0 ||
		binding.Session == "" || len(binding.Session) > maxIDBytes || binding.RedirectBoot != "" {
		return ErrEnvelope
	}
	e := in.GetEnvelope()
	if e == nil || e.Bind || e.Uid != binding.Uid || e.Session != binding.Session ||
		TokenOf(e) != TokenOf(binding) || e.RedirectBoot != "" || e.CommandId == "" ||
		len(e.CommandId) > maxIDBytes || len(e.Digest) != sha256.Size {
		return ErrEnvelope
	}
	clone, ok := proto.Clone(in).(Request)
	if !ok {
		return ErrEnvelope
	}
	clone.GetEnvelope().Digest = nil
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(clone)
	if err != nil {
		return ErrEnvelope
	}
	digest := sha256.Sum256(data)
	if !bytes.Equal(e.Digest, digest[:]) {
		return ErrEnvelope
	}
	key := commandKey{session: e.Session, id: e.CommandId, uid: e.Uid}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().UnixMilli()
	if now < w.watermark || e.DeadlineMs <= now || e.DeadlineMs > now+maxLifetime.Milliseconds() {
		return ErrEnvelope
	}
	w.watermark = now
	// Keep accepted keys for the maximum lifetime, even when deadlines arrive
	// out of order. A full window rejects new commands instead of evicting old ones.
	for len(w.queue) > 0 && w.queue[0].until <= now {
		delete(w.seen, w.queue[0].key)
		w.queue[0] = accepted{}
		w.queue = w.queue[1:]
	}
	if prev, found := w.seen[key]; found {
		if prev != digest {
			return ErrEnvelope
		}
		return ErrDuplicate
	}
	if len(w.seen) >= maxCommands {
		return ErrWindowFull
	}
	if w.seen == nil {
		w.seen = make(map[commandKey][sha256.Size]byte)
	}
	w.seen[key] = digest
	w.queue = append(w.queue, accepted{key: key, until: now + maxLifetime.Milliseconds()})
	return nil
}
