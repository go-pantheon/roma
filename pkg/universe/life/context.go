package life

import (
	"context"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
)

type Context interface {
	context.Context
	EventManageable
	Responsive

	Now() time.Time
	ClientIP() string

	UID() int64
	OID() int64
	SID() int64

	UnsafeObject() any

	Changed(modules ...ModuleKey)
	ChangedImmediately(modules ...ModuleKey)
	Changes() (dirty, immediate bool)
	WorkerDone() <-chan struct{}
	Checkpoint() error
	HasSession() bool
	OwnerEpoch() int64
}

var _ Context = (*workerContext)(nil)

type workerContext struct {
	context.Context
	EventManageable
	Responsive

	once sync.Once

	w         *Worker
	persister Persistent
	stop      <-chan struct{}
	ctime     time.Time
	clientIP  string
	uid       int64
	sid       int64

	changedImmediately bool
	dirty              bool
}

func NewContext(ctx context.Context, w *Worker, r Responsive) Context {
	c := &workerContext{
		Context:         ctx,
		EventManageable: &emitter{w: w, ctx: ctx, reply: r},
		Responsive:      r,
		w:               w,
		persister:       w.p,
		stop:            w.stop,
		clientIP:        xcontext.ClientIP(ctx),
	}

	if uid, err := xcontext.UID(ctx); err == nil {
		c.uid = uid
	}

	if sid, err := xcontext.SID(ctx); err == nil {
		c.sid = sid
	}

	return c
}

func (c *workerContext) Changes() (bool, bool) { return c.dirty, c.changedImmediately }

// Player commits a full snapshot. Coalesce all module changes within this event.
func (c *workerContext) Changed(...ModuleKey) { c.dirty = true }

func (c *workerContext) ChangedImmediately(...ModuleKey) {
	c.dirty = true
	c.changedImmediately = true
}

func (c *workerContext) Now() time.Time {
	c.once.Do(func() {
		c.ctime = time.Now()
	})

	return c.ctime
}

func (c *workerContext) ClientIP() string {
	return c.clientIP
}

func (c *workerContext) UID() int64 {
	return c.uid
}

func (c *workerContext) OID() int64 {
	return c.persister.ID()
}

func (c *workerContext) SID() int64 {
	return c.sid
}

func (c *workerContext) UnsafeObject() any {
	return c.persister.UnsafeObject()
}

func (c *workerContext) WorkerDone() <-chan struct{} {
	return c.stop
}

// Checkpoint commits dirty state mid-event using the worker's single-key CAS
// checkpoint path. A failure latches checkpointErr so worker.execute and
// worker.drain abort the actor immediately without retrying Save or Release.
func (c *workerContext) Checkpoint() error {
	if c.w.checkpointErr != nil {
		return c.w.checkpointErr
	}
	if !c.dirty && !c.w.dirty {
		return nil
	}
	c.w.dirty = true
	if err := c.w.checkpoint(); err != nil {
		c.w.checkpointErr = err
		return err
	}
	c.dirty = false
	c.changedImmediately = false
	return nil
}

func (c *workerContext) HasSession() bool {
	return c.w.HasSession()
}

func (c *workerContext) OwnerEpoch() int64 {
	if c.persister == nil {
		return 0
	}
	return c.persister.Token().Epoch
}
