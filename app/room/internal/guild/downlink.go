package guild

import (
	"context"
	"slices"
	"sync"
)

// DownlinkEvent carries an ownership-fenced guild event emitted strictly after
// a confirmed CAS Save (never sent over un-fenced Redis public broadcast).
type DownlinkEvent struct {
	GuildID    int64
	Epoch      int64
	BootID     string
	Version    int64
	TargetUIDs []int64
	Seq        int32
	Payload    []byte
}

// DownlinkPublisher delivers ownership-fenced entity events to gateways.
type DownlinkPublisher interface {
	Publish(ctx context.Context, evt DownlinkEvent) error
}

type watermark struct {
	epoch   int64
	version int64
}

// DownlinkFence enforces receiver-side monotonic (Epoch, Version) fencing per
// GuildID so late events from a fenced old owner can never overwrite newer state.
type DownlinkFence struct {
	mu    sync.Mutex
	marks map[int64]watermark
}

func NewDownlinkFence() *DownlinkFence {
	return &DownlinkFence{marks: make(map[int64]watermark)}
}

// Accept returns true and advances the watermark iff (evt.Epoch, evt.Version) is
// strictly newer than the last accepted event for evt.GuildID.
func (f *DownlinkFence) Accept(evt DownlinkEvent) bool {
	if evt.GuildID <= 0 || evt.Epoch <= 0 || evt.Version <= 0 {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.marks[evt.GuildID]
	if ok {
		if evt.Epoch < cur.epoch {
			return false
		}
		if evt.Epoch == cur.epoch && evt.Version <= cur.version {
			return false
		}
	}
	f.marks[evt.GuildID] = watermark{epoch: evt.Epoch, version: evt.Version}
	return true
}

// SetDownlinkPublisher installs the optional ownership-fenced event publisher.
func (r *Runtime) SetDownlinkPublisher(p DownlinkPublisher) {
	if r == nil {
		return
	}
	r.dirMu.Lock()
	r.downlink = p
	r.dirMu.Unlock()
}

func (r *Runtime) getDownlinkPublisher() DownlinkPublisher {
	r.dirMu.RLock()
	p := r.downlink
	r.dirMu.RUnlock()
	return p
}

func (r *Runtime) emitGuildMessageEvent(ctx context.Context, a *guildSlot, msg Message, payload []byte) {
	pub := r.getDownlinkPublisher()
	if pub == nil || !r.validActivation(a) {
		return
	}
	targets := make([]int64, len(a.State.Members))
	for i, m := range a.State.Members {
		targets[i] = m.UID
	}
	_ = pub.Publish(ctx, DownlinkEvent{
		GuildID:    a.ID,
		Epoch:      a.Token.Epoch,
		BootID:     a.Token.BootID,
		Version:    a.State.Version,
		TargetUIDs: slices.Clone(targets),
		Seq:        SeqV2PostMessage,
		Payload:    slices.Clone(payload),
	})
}
