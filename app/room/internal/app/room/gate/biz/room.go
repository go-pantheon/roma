package biz

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/domain"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/pkg/space"
)

type RoomUseCase struct {
	directory domain.Directory
	runtime   *space.Runtime
	shard     placement.Shard
	drain     func()
}

func NewRoomUseCase(repo domain.Directory, shard placement.Shard) (*RoomUseCase, func()) {
	runtime := space.NewRuntime(repo, func(id int64, err error) {
		slog.Error("room checkpoint failed, dropping provisional state", "id", id, "error", err)
	})
	drain := sync.OnceFunc(func() {
		ctx := context.Background()
		if err := runtime.Stop(ctx); err != nil {
			slog.ErrorContext(ctx, "room drain incomplete", "error", err)
		}
	})
	return &RoomUseCase{directory: repo, runtime: runtime, shard: shard, drain: drain}, drain
}

// Drain closes admission before deregistration. Wire also calls it on startup failure.
func (uc *RoomUseCase) Drain() { uc.drain() }

func (uc *RoomUseCase) identity(ctx context.Context, body int64) (int64, int64, error) {
	uid, oid := xcontext.UIDOrZero(ctx), xcontext.OIDOrZero(ctx)
	if uid <= 0 || !uc.shard.Owns(oid) || body != 0 && body != oid {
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
	return uc.runtime.Execute(ctx, c, time.Now().Unix())
}

func (uc *RoomUseCase) List(ctx context.Context, page, size int64) ([]space.State, error) {
	if _, _, err := uc.identity(ctx, 0); err != nil {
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
	return uc.directory.List(ctx, (page-1)*size, size)
}

func (uc *RoomUseCase) Detail(ctx context.Context, id int64) (space.State, error) {
	uid, oid, err := uc.identity(ctx, id)
	if err != nil {
		return space.State{}, err
	}
	s, err := uc.runtime.Load(ctx, oid)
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
