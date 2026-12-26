package core

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type pausedUser struct {
	domain.UserRepo
	domain.UserCache
	started, resume chan struct{}
	version, sid    int64
	writes          []int64
	cached          int64
}

func (r *pausedUser) Get(context.Context, int64, time.Time) *dbv1.UserProto { return nil }
func (r *pausedUser) Put(_ context.Context, _ int64, p *dbv1.UserProto, _ time.Time) {
	r.cached = p.Version
}
func (r *pausedUser) QueryByID(_ context.Context, id int64, p *dbv1.UserProto, _ []life.ModuleKey) error {
	p.Id = id
	p.Version = r.version
	return nil
}
func (r *pausedUser) IncVersion(_ context.Context, _ int64, v int64) error { r.version = v; return nil }
func (r *pausedUser) UpdateByID(_ context.Context, _ int64, p *dbv1.UserProto) error {
	r.writes = append(r.writes, p.Version)
	if len(r.writes) == 1 {
		close(r.started)
		<-r.resume
	}
	if r.version != p.Version-1 {
		return xerrors.ErrDBRecordNotAffected
	}
	r.version, r.sid = p.Version, p.Sid
	return nil
}

func TestStopAfterTakeover(t *testing.T) {
	t.Parallel()
	r := &pausedUser{started: make(chan struct{}), resume: make(chan struct{}), version: 99}
	m, stop := NewManager(slog.Default(), nil, domain.NewUserDomain(r, slog.Default(), r), nil)
	defer stop()
	w, err := m.Worker(t.Context(), 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	require.NoError(t, w.EmitEventFunc(func(c life.Context) error {
		c.(Context).User().SID = 1
		c.ChangedImmediately()
		return nil
	}))
	select {
	case <-r.started:
	case <-time.After(time.Second):
		t.Fatal("no snapshot")
	}
	r.version, r.sid = 101, 2
	close(r.resume)
	select {
	case <-w.WaitStopped():
	case <-time.After(time.Second):
		t.Fatal("no stop")
	}
	t.Logf("attempts=%v version=%d sid=%d cached=%d", r.writes, r.version, r.sid, r.cached)
	require.Equal(t, int64(2), r.sid)
	require.Len(t, r.writes, 1)
	require.Zero(t, r.cached)
}
