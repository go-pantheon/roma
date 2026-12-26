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
}

var _ Context = (*workerContext)(nil)

type workerContext struct {
	context.Context
	EventManageable
	Responsive

	once sync.Once

	persister Persistent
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
		persister:       w.p,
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
