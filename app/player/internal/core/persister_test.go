package core

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type testNode struct{ retired atomic.Bool }

func (n *testNode) Valid() bool                                 { return !n.retired.Load() }
func (n *testNode) Retire()                                     { n.retired.Store(true) }
func (*testNode) BootID() string                                { return "node" }
func (n *testNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type pausedUser struct {
	node             testNode
	started, resume  chan struct{}
	token            ownership.Token
	doc              bson.M
	writes, releases []int64
	failure          error
	acquires         int
}

func (r *pausedUser) Valid(t ownership.Token) bool { return r.node.Valid() && t == r.token }
func (r *pausedUser) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	r.acquires++
	if r.doc == nil {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		r.doc = create
		r.doc["id"] = id
	}
	r.token = ownership.Token{BootID: r.node.BootID(), Epoch: int64(r.acquires), ActivationID: "activation"}
	raw, err := bson.Marshal(r.doc)
	return r.token, raw, err
}
func (r *pausedUser) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	r.writes = append(r.writes, version)
	if r.started != nil && len(r.writes) == 1 {
		close(r.started)
		<-r.resume
	}
	if r.failure != nil {
		return r.failure
	}
	if id != r.doc["id"] || token != r.token || version != r.doc["version"] {
		return ownership.ErrFenced
	}
	for _, k := range []string{"version", "id", "_id", "ownership"} {
		if _, ok := set[k]; ok {
			return errors.New("illegal update")
		}
	}
	raw, err := bson.Marshal(set)
	if err != nil {
		return err
	}
	if err = bson.Unmarshal(raw, &r.doc); err != nil {
		return err
	}
	r.doc["version"] = version + 1
	return nil
}
func (r *pausedUser) Release(_ context.Context, id int64, token ownership.Token, version int64) error {
	r.releases = append(r.releases, version)
	if id != r.doc["id"] || token != r.token || version != r.doc["version"] {
		return ownership.ErrFenced
	}
	return nil
}

func gate(ctx context.Context) context.Context {
	return xcontext.AppendToServerContext(ctx, xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5")
}

func TestStopAfterTakeover(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := &pausedUser{started: make(chan struct{}), resume: make(chan struct{}), doc: bson.M{"id": int64(17), "sid": int64(1), "version": int64(100), "initializing": false, "server_version": "", "modules": bson.M{}}}
		m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
		defer stop()
		var ran atomic.Int32
		m.RegisterSecondTick(func(Context) error { ran.Add(1); return nil })
		s, err := m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
		require.NoError(t, err)
		var delayed life.EventManageable
		result := make(chan error, 1)
		go func() {
			result <- s.Call(func(c life.Context, _ *ownership.Window) error {
				delayed = c
				c.ChangedImmediately()
				return c.EmitEventFunc(func(life.Context) error { ran.Add(1); return nil })
			})
		}()
		<-r.started
		r.doc["version"], r.doc["sid"] = int64(101), int64(2)
		time.Sleep(2 * time.Second)
		go stop()
		synctest.Wait()
		require.Error(t, delayed.EmitEventFunc(func(life.Context) error { ran.Add(1); return nil }))
		close(r.resume)
		require.ErrorIs(t, <-result, ownership.ErrFenced)
		synctest.Wait()
		require.Equal(t, int64(2), r.doc["sid"])
		require.Equal(t, []int64{100}, r.writes)
		require.Empty(t, r.releases)
		require.Zero(t, ran.Load())
		require.False(t, s.Valid())
	})
}

func TestPlayerCheckpointAndReload(t *testing.T) {
	t.Parallel()
	r := new(pausedUser)
	ctx := gate(t.Context())
	m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop()
	m.RegisterOnCreatedEvent(func(c Context) error { c.User().SID = c.SID(); return nil })
	s, err := m.Connect(ctx, 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	require.Equal(t, []int64{0}, r.writes)
	err = s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(Context).User()
		u.Basic().Name = "player"
		u.Room().Id = 72
		c.ChangedImmediately()
		return c.EmitEventFunc(func(next life.Context) error {
			next.(Context).User().SID = 9
			next.Changed()
			return nil
		})
	})
	require.NoError(t, err)
	s2, err := m.Connect(ctx, 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	s.Close()
	require.True(t, s2.Valid())
	require.False(t, s.Valid())
	require.Equal(t, s.Token(), s2.Token())
	require.Equal(t, 1, r.acquires)
	require.NoError(t, m.Stop(t.Context()))
	require.Equal(t, []int64{0, 1, 2}, r.writes)
	require.Equal(t, []int64{3}, r.releases)
	m2, stop2 := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop2()
	s3, err := m2.Connect(ctx, 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	require.NotEqual(t, s2.Token(), s3.Token())
	var name string
	var room, sid, version int64
	require.NoError(t, s3.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(Context).User()
		name, room, sid, version = u.Basic().Name, u.Room().Id, u.SID, u.Version
		return nil
	}))
	require.Equal(t, "player", name)
	require.Equal(t, int64(72), room)
	require.Equal(t, int64(9), sid)
	require.Equal(t, int64(3), version)
}

func TestPlayerUnknownFreezesQueue(t *testing.T) {
	t.Parallel()
	r := &pausedUser{failure: ownership.ErrUnknown, doc: bson.M{"id": int64(17), "sid": int64(1), "version": int64(100), "initializing": false, "server_version": "", "modules": bson.M{}}}
	m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop()
	s, err := m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	err = s.Call(func(c life.Context, _ *ownership.Window) error { c.ChangedImmediately(); return nil })
	require.ErrorIs(t, err, ownership.ErrUnknown)
	require.False(t, r.node.Valid())
	require.Empty(t, r.releases)
	require.Len(t, r.writes, 1)
	_, err = m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
	require.Error(t, err)
	require.Equal(t, 1, r.acquires)
}

func TestPlayerConcurrentConnect(t *testing.T) {
	t.Parallel()
	r := new(pausedUser)
	m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop()
	var wg sync.WaitGroup
	sessions := make([]*life.Session, 32)
	errs := make([]error, len(sessions))
	ctx := gate(t.Context())
	for i := range sessions {
		wg.Go(func() { sessions[i], errs[i] = m.Connect(ctx, 17, NewResponser(mockSendFunc)) })
	}
	wg.Wait()
	var active int
	for i, s := range sessions {
		require.NoError(t, errs[i])
		if s.Valid() {
			active++
		}
	}
	require.Equal(t, 1, active)
	require.Equal(t, 1, r.acquires)
}

func BenchmarkResidentPlayer(b *testing.B) {
	r := new(pausedUser)
	m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop()
	s, err := m.Connect(gate(b.Context()), 17, NewResponser(mockSendFunc))
	require.NoError(b, err)
	f := func(c life.Context, _ *ownership.Window) error { c.Changed(); return nil }
	b.ReportAllocs()
	for b.Loop() {
		if err := s.Call(f); err != nil {
			b.Fatal(err)
		}
	}
	require.Equal(b, 1, r.acquires)
}

func TestPlayerReconnectAndIdleUnload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := new(pausedUser)
		m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
		defer stop()
		connect := func() *life.Session {
			s, err := m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
			require.NoError(t, err)
			return s
		}
		first := connect()
		var previous life.EventManageable
		require.NoError(t, first.Call(func(c life.Context, _ *ownership.Window) error {
			previous = c
			c.(Context).User().SID = 6
			c.Changed()
			return nil
		}))
		first.Close()
		time.Sleep(4 * time.Second)
		second := connect()
		require.Equal(t, first.Token(), second.Token())
		time.Sleep(13 * time.Second)
		synctest.Wait()
		require.True(t, second.Valid())
		require.Empty(t, r.releases)
		require.Equal(t, []int64{0, 1}, r.writes)
		second.Close()
		time.Sleep(17 * time.Second)
		synctest.Wait()
		require.Equal(t, []int64{2}, r.releases)
		third := connect()
		require.NotEqual(t, first.Token(), third.Token())
		require.Error(t, previous.EmitEventFunc(func(c life.Context) error {
			c.(Context).User().SID = 99
			c.ChangedImmediately()
			return nil
		}))
		require.NoError(t, m.Stop(t.Context()))
		require.Equal(t, int64(6), r.doc["sid"])
		require.Equal(t, []int64{2, 2}, r.releases)
	})
}

func TestPlayerReservationRequiresAuthorizedCreation(t *testing.T) {
	t.Parallel()
	r := &pausedUser{doc: bson.M{"id": int64(17), "version": int64(0), "sid": int64(0), "server_version": "", "modules": bson.M{}, "initializing": true}}
	m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
	defer stop()
	var created atomic.Int32
	m.RegisterOnCreatedEvent(func(Context) error { created.Add(1); return nil })
	err := m.ExecuteEvent(t.Context(), 17, func(life.Context) error { return errors.New("unexpected admin execution") })
	require.ErrorIs(t, err, ownership.ErrMissing)
	require.Zero(t, created.Load())
	require.Equal(t, []int64{0}, r.releases)
	_, err = m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	require.Equal(t, int32(1), created.Load())
	require.Equal(t, []int64{0}, r.writes)
	require.Equal(t, false, r.doc["initializing"])
}

func TestPlayerRejectsInvalidInitialization(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]bson.M{
		"missing reservation marker": {"version": int64(0)},
		"missing committed marker":   {"version": int64(1)},
		"missing version":            {"initializing": true},
		"null version":               {"version": nil, "initializing": true},
		"boolean version":            {"version": true, "initializing": false},
		"negative version":           {"version": int64(-1), "initializing": false},
		"zero committed":             {"version": int64(0), "initializing": false},
		"positive reservation":       {"version": int64(1), "initializing": true},
		"invalid marker":             {"version": int64(1), "initializing": 0},
		"reservation with modules":   {"version": int64(0), "initializing": true, "modules": bson.M{"status": bson.M{"status": bson.M{}}}},
		"reservation with sid":       {"version": int64(0), "initializing": true, "sid": int64(5)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc := bson.M{"id": int64(17), "sid": int64(0), "server_version": "", "modules": bson.M{}}
			maps.Copy(doc, state)
			r := &pausedUser{doc: doc}
			m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r), nil)
			defer stop()
			var callback atomic.Bool
			m.RegisterOnCreatedEvent(func(Context) error { callback.Store(true); return nil })
			m.RegisterOnLoadEvent(func(Context) error { callback.Store(true); return nil })
			err := m.ExecuteEvent(t.Context(), 17, func(life.Context) error { callback.Store(true); return nil })
			require.Error(t, err)
			require.NotErrorIs(t, err, ownership.ErrMissing)
			session, err := m.Connect(gate(t.Context()), 17, NewResponser(mockSendFunc))
			require.Error(t, err)
			require.Nil(t, session)
			require.False(t, callback.Load())
			require.Empty(t, r.writes)
			require.Len(t, r.releases, 2)
		})
	}
}
