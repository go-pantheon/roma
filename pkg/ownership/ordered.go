package ownership

import (
	"container/list"
	"crypto/sha256"
	"strconv"
	"strings"
)

const maxReadSessions = 1024

// Zero selects ordinary per-command accounting, including legacy detail IDs.
func readOrdinal(id, session string, detail bool) (uint64, error) {
	rest, ordered := strings.CutPrefix(id, "rd1:")
	if !ordered {
		return 0, nil
	}
	owner, digits, ok := strings.Cut(rest, ":")
	if !detail || !ok || owner != session || digits == "" || digits[0] == '0' {
		return 0, ErrEnvelope
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, ErrEnvelope
	}
	return n, nil
}

type readSession struct {
	uid     int64
	session string
}

type readMark struct {
	key     readSession
	ordinal uint64
	digest  [sha256.Size]byte
	until   int64
	floor   int64
}

// Window.mu protects both classes. Only a successful read moves its entry
// to the back, so expiration always follows the order of last admission.
type readWindow struct {
	sessions map[readSession]*list.Element
	expiry   list.List
	floor    int64
}

func (w *readWindow) expire(now int64) {
	for w.expiry.Len() != 0 {
		elem := w.expiry.Front()
		mark := elem.Value.(*readMark)
		if mark.until > now {
			return
		}
		delete(w.sessions, mark.key)
		w.expiry.Remove(elem)
	}
}

func (w *readWindow) accept(key readSession, ordinal uint64, digest [sha256.Size]byte, deadline, until int64) error {
	if elem := w.sessions[key]; elem != nil {
		mark := elem.Value.(*readMark)
		if ordinal == mark.ordinal && digest == mark.digest {
			return ErrDuplicate
		}
		if ordinal <= mark.ordinal {
			return ErrEnvelope
		}
		if deadline <= mark.floor {
			return ErrReadWindowFull
		}
		mark.ordinal, mark.digest, mark.until = ordinal, digest, until
		w.expiry.MoveToBack(elem)
		return nil
	}
	if len(w.sessions) >= maxReadSessions {
		w.floor = max(w.floor, deadline)
		return ErrReadWindowFull
	}
	if deadline <= w.floor {
		return ErrReadWindowFull
	}
	if w.sessions == nil {
		w.sessions = make(map[readSession]*list.Element)
	}
	// Inherit prior refusals even for higher ordinals, but never apply
	// subsequent refusals of other sessions to this one.
	mark := &readMark{key: key, ordinal: ordinal, digest: digest, until: until, floor: w.floor}
	w.sessions[key] = w.expiry.PushBack(mark)
	return nil
}
