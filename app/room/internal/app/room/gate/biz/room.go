package biz

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
)

type RoomUseCase struct {
	directory domain.Directory
	runtime   *space.Runtime
	node      ownership.Node
	stopped   atomic.Bool
	done      chan struct{}
	drain     func()
	drainErr  error
}

func NewRoomUseCase(repo domain.Directory, node ownership.Node) (*RoomUseCase, func()) {
	runtime := space.NewRuntime(repo, func(id int64, err error) {
		slog.Error("room activation stopped", "id", id, "error", err)
	})
	uc := &RoomUseCase{directory: repo, runtime: runtime, node: node, done: make(chan struct{})}
	watch, cancel := context.WithCancel(context.Background())
	ownership.Progress(node)
	go func() { defer close(uc.done); runtime.Watch(watch, node) }()
	uc.drain = sync.OnceFunc(func() {
		uc.stopped.Store(true)
		cancel()
		<-uc.done
		ctx := context.Background()
		uc.drainErr = runtime.Stop(ctx)
		if uc.drainErr != nil {
			slog.ErrorContext(ctx, "room drain incomplete", "error", uc.drainErr)
		}
	})
	return uc, uc.drain
}

// Done closes when admission monitoring stops on drain or boot retirement.
func (uc *RoomUseCase) Done() <-chan struct{} { return uc.done }

// Drain closes admission before deregistration. Wire also calls it on startup failure.
func (uc *RoomUseCase) Drain() { uc.drain() }

// DrainResult waits for the same drain used by the shutdown hook and Wire cleanup.
func (uc *RoomUseCase) DrainResult() error {
	uc.Drain()
	return uc.drainErr
}

func (uc *RoomUseCase) identity(ctx context.Context, body int64) (int64, int64, error) {
	uid, oid := xcontext.UIDOrZero(ctx), xcontext.OIDOrZero(ctx)
	if uid <= 0 || oid <= 0 || body != 0 && body != oid {
		return 0, 0, space.ErrInvalid
	}
	return uid, oid, nil
}

func (uc *RoomUseCase) Execute(ctx context.Context, c space.Command) (space.State, error) {
	uid, oid, err := uc.identity(ctx, c.ID)
	if err != nil {
		return space.State{}, err
	}
	c.Actor, c.ID = uid, oid
	b, err := uc.bound(ctx, false)
	if err != nil {
		return space.State{}, err
	}
	return uc.runtime.Execute(ctx, b.a, c, time.Now().Unix())
}

func (uc *RoomUseCase) List(ctx context.Context, page, size int64) ([]space.State, error) {
	b, err := uc.bound(ctx, true)
	if err != nil {
		return nil, err
	}
	if page == 0 {
		page = 1
	}
	if size == 0 {
		size = 20
	}
	if page < 1 || page > 10000 || size < 1 || size > 100 {
		return nil, space.ErrInvalid
	}
	var result []space.State
	err = uc.runtime.List(ctx, b.uid, func() error {
		if !uc.node.Valid() {
			return ownership.ErrFenced
		}
		var e error
		result, e = uc.directory.List(ctx, (page-1)*size, size)
		return e
	})
	return result, err
}

func (uc *RoomUseCase) Detail(ctx context.Context, id int64) (space.State, error) {
	uid, _, err := uc.identity(ctx, id)
	if err != nil {
		return space.State{}, err
	}
	b, err := uc.bound(ctx, false)
	if err != nil {
		return space.State{}, err
	}
	s, err := uc.runtime.Load(ctx, b.a)
	if err != nil {
		return space.State{}, err
	}
	if s.Closed {
		return space.State{}, space.ErrMissing
	}
	if uid != s.Owner {
		s.Invitees = nil
		s.Requests = nil
	}
	if !s.Has(uid) {
		s.Members = nil
	}
	return s, nil
}

type bindingKey struct{}

type Binding struct {
	uc         *RoomUseCase
	uid, oid   int64
	a          *space.Activation
	listWindow ownership.Window
	closed     atomic.Bool
}

func (uc *RoomUseCase) Bind(ctx context.Context, list, create bool) (*Binding, error) {
	uid, oid, err := uc.identity(ctx, 0)
	if err != nil || list && (oid != 1 || create) {
		return nil, space.ErrInvalid
	}
	if uc.stopped.Load() {
		return nil, actor.ErrStopped
	}
	if !uc.node.Valid() {
		return nil, ownership.ErrFenced
	}
	b := &Binding{uc: uc, uid: uid, oid: oid}
	if !list {
		b.a, err = uc.runtime.Bind(ctx, oid, create)
		if err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *Binding) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, bindingKey{}, b)
}
func (b *Binding) Valid() bool {
	return !b.closed.Load() && !b.uc.stopped.Load() && b.uc.node.Valid() && (b.a == nil || b.uc.runtime.Valid(b.a))
}
func (b *Binding) Token() ownership.Token {
	if b.a == nil {
		return ownership.Token{}
	}
	return b.a.Token()
}
func (b *Binding) Window() *ownership.Window {
	if b.a == nil {
		return &b.listWindow
	}
	return &b.a.Window
}
func (b *Binding) Close() {
	if !b.closed.Swap(true) && b.a != nil {
		b.uc.runtime.Unbind(b.a)
	}
}

func (uc *RoomUseCase) bound(ctx context.Context, list bool) (*Binding, error) {
	if uc.stopped.Load() {
		return nil, actor.ErrStopped
	}
	b, ok := ctx.Value(bindingKey{}).(*Binding)
	if !ok || b.closed.Load() || b.uc != uc || (b.a == nil) != list || b.uid != xcontext.UIDOrZero(ctx) || b.oid != xcontext.OIDOrZero(ctx) {
		return nil, space.ErrInvalid
	}
	return b, nil
}
