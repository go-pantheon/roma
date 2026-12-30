// Package guild implements formal Mercury client tasks for the binary mod=8
// guild protocol.
package guild

import (
	"fmt"
	"sync"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/task"
	"github.com/go-pantheon/roma/pkg/clientwire"
)

var _ task.Taskable = (*Task)(nil)

// AssertFunc optionally validates a decoded guild reply inside Receive.
type AssertFunc func(ctx core.Worker, reply clientwire.GuildReply) error

// Task executes one of the four formal guild operations against an explicit
// positive guild ID without falling back to the session UID.
type Task struct {
	Seq       cliseq.GuildSeq
	GuildID   int64
	TargetUID int64
	Assert    AssertFunc

	mu       sync.Mutex
	reply    clientwire.GuildReply
	hasReply bool
}

func NewCreateTask(guildID int64, assert AssertFunc) *Task {
	return &Task{Seq: cliseq.GuildSeq_GuildCreate, GuildID: guildID, Assert: assert}
}

func NewApplyTask(guildID int64, assert AssertFunc) *Task {
	return &Task{Seq: cliseq.GuildSeq_GuildApply, GuildID: guildID, Assert: assert}
}

func NewApproveTask(guildID, targetUID int64, assert AssertFunc) *Task {
	return &Task{Seq: cliseq.GuildSeq_GuildApprove, GuildID: guildID, TargetUID: targetUID, Assert: assert}
}

func NewDetailTask(guildID int64, assert AssertFunc) *Task {
	return &Task{Seq: cliseq.GuildSeq_GuildDetail, GuildID: guildID, Assert: assert}
}

func (t *Task) Type() task.Type {
	return task.TypeCommon
}

// RouteID validates the explicit positive guild ID and request parameters
// before any packet index is consumed or bytes are transmitted.
func (t *Task) RouteID(_ core.Worker) (int64, error) {
	if t == nil {
		return 0, fmt.Errorf("guild task is nil")
	}
	if t.GuildID <= 0 {
		return 0, fmt.Errorf("positive guild ID required for seq=%d", t.Seq)
	}
	if _, err := clientwire.EncodeGuildRequest(int32(t.Seq), t.TargetUID); err != nil {
		return 0, err
	}
	return t.GuildID, nil
}

func (t *Task) CSPacket() *clipkt.Packet {
	data, _ := clientwire.EncodeGuildRequest(int32(t.Seq), t.TargetUID)
	return &clipkt.Packet{
		Mod:  int32(climod.ModuleID_Guild),
		Seq:  int32(t.Seq),
		Data: data,
	}
}

func (t *Task) Receive(ctx core.Worker, p *clipkt.Packet) error {
	if ctx == nil || ctx.UID() <= 0 {
		return fmt.Errorf("positive worker uid required")
	}
	if err := clientwire.ValidateGuildPacketHeader(p); err != nil {
		return err
	}
	if p.Seq != int32(t.Seq) {
		return fmt.Errorf("guild reply seq mismatch: got %d want %d", p.Seq, t.Seq)
	}
	if p.Index <= 0 {
		return fmt.Errorf("guild reply index must be positive, got %d", p.Index)
	}
	if p.Obj != t.GuildID || p.RouteId != t.GuildID {
		return fmt.Errorf("guild reply route/obj mismatch: route=%d obj=%d want=%d", p.RouteId, p.Obj, t.GuildID)
	}
	reply, err := clientwire.DecodeGuildReply(p.Data)
	if err != nil {
		return err
	}
	if err := clientwire.ValidateGuildReplyForOperation(ctx.UID(), int32(t.Seq), t.TargetUID, reply); err != nil {
		return err
	}
	t.mu.Lock()
	t.reply = reply
	t.hasReply = true
	t.mu.Unlock()
	if t.Assert != nil {
		return t.Assert(ctx, reply)
	}
	return nil
}

// Reply returns the decoded guild reply stored by Receive.
func (t *Task) Reply() (clientwire.GuildReply, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reply, t.hasReply
}
