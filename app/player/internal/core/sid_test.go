package core

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func gateWithSID(ctx context.Context, sid string) context.Context {
	return xcontext.AppendToServerContext(ctx,
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, sid,
	)
}

type sidTestRepo struct {
	mu           sync.Mutex
	node         testNode
	token        ownership.Token
	doc          bson.M
	writes       []int64
	releases     []int64
	acquires     int
	releaseErr   error
	acquireBlock chan struct{}
	acquireHit   chan struct{}
}

func (r *sidTestRepo) Valid(t ownership.Token) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.node.Valid() && t == r.token
}

func (r *sidTestRepo) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if r.acquireHit != nil {
		select {
		case r.acquireHit <- struct{}{}:
		default:
		}
	}
	if r.acquireBlock != nil {
		<-r.acquireBlock
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.acquires++
	if r.doc == nil {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		r.doc = create
		r.doc["id"] = id
	}
	r.token = ownership.Token{BootID: r.node.BootID(), Epoch: int64(r.acquires), ActivationID: "sid-act"}
	raw, err := bson.Marshal(r.doc)
	return r.token, raw, err
}

func (r *sidTestRepo) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, version)
	if id != r.doc["id"] || token != r.token || version != r.doc["version"] {
		return ownership.ErrFenced
	}
	raw, err := bson.Marshal(set)
	if err != nil {
		return err
	}
	var next bson.M
	if err := bson.Unmarshal(raw, &next); err != nil {
		return err
	}
	next["id"] = id
	next["version"] = version + 1
	r.doc = next
	return nil
}

func (r *sidTestRepo) Release(_ context.Context, id int64, token ownership.Token, version int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases = append(r.releases, version)
	if r.releaseErr != nil {
		return r.releaseErr
	}
	if id != r.doc["id"] || token != r.token || version != r.doc["version"] {
		return ownership.ErrFenced
	}
	return nil
}

func committedPlayerWithSID(t testing.TB, sid int64) bson.M {
	t.Helper()
	doc := committedPlayer(t)
	doc["sid"] = sid
	return doc
}

func TestPlayerSIDColdCreationReservationAndReloadAcrossActivations(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := new(sidTestRepo)
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
		defer stop()
		m.RegisterOnCreatedEvent(func(c Context) error {
			c.User().SID = c.SID()
			return nil
		})

		s1, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.NoError(t, err)
		require.Equal(t, int64(7), r.doc["sid"])
		require.Equal(t, false, r.doc["initializing"])
		require.Equal(t, []int64{0}, r.writes)

		require.NoError(t, s1.Call(func(c life.Context, _ *ownership.Window) error {
			c.(Context).User().Basic().Name = "Nova73"
			c.ChangedImmediately()
			return nil
		}))
		tok1 := s1.Token()
		s1.Close()

		// Wait past idle grace so the first activation drains and releases cleanly.
		time.Sleep(17 * time.Second)
		synctest.Wait()
		require.Equal(t, []int64{2}, r.releases)

		// Second independent activation reloads persisted SID=7 and Name="Nova73".
		s2, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.NoError(t, err)
		require.NotEqual(t, tok1, s2.Token())
		var gotName string
		var gotSID int64
		require.NoError(t, s2.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(Context).User()
			gotName, gotSID = u.Basic().Name, u.SID
			return nil
		}))
		require.Equal(t, "Nova73", gotName)
		require.Equal(t, int64(7), gotSID)
		require.Equal(t, 2, r.acquires)
	})
}

func TestPlayerSIDPersistedDocCrossServerAndLegacyZeroCompatibility(t *testing.T) {
	t.Parallel()

	t.Run("positive_doc_sid7_rejected_on_server1_and_releases_ownership", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{doc: committedPlayerWithSID(t, 7)}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(1))
		defer stop()

		var loaded atomic.Bool
		m.RegisterOnLoadEvent(func(Context) error { loaded.Store(true); return nil })

		s, err := m.Connect(gateWithSID(t.Context(), "1"), 17, NewResponser(mockSendFunc))
		require.ErrorIs(t, err, ownership.ErrWrongServer)
		require.Nil(t, s)
		require.False(t, loaded.Load())
		require.Equal(t, 1, r.acquires)
		require.Empty(t, r.writes)
		require.Equal(t, []int64{100}, r.releases)
		require.True(t, r.node.Valid())
	})

	t.Run("positive_doc_sid1_rejected_on_server7_and_releases_ownership", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{doc: committedPlayerWithSID(t, 1)}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
		defer stop()

		s, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.ErrorIs(t, err, ownership.ErrWrongServer)
		require.Nil(t, s)
		require.Equal(t, 1, r.acquires)
		require.Empty(t, r.writes)
		require.Equal(t, []int64{100}, r.releases)
		require.True(t, r.node.Valid())
	})

	t.Run("legacy_zero_doc_allowed_on_server1", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{doc: committedPlayerWithSID(t, 0)}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(1))
		defer stop()

		s, err := m.Connect(gateWithSID(t.Context(), "1"), 17, NewResponser(mockSendFunc))
		require.NoError(t, err)
		require.True(t, s.Valid())
		require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
			c.(Context).User().Basic().Name = "legacy-ok"
			c.ChangedImmediately()
			return nil
		}))
		require.Equal(t, []int64{100}, r.writes)
	})

	t.Run("legacy_zero_doc_rejected_on_server7_and_releases_ownership", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{doc: committedPlayerWithSID(t, 0)}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
		defer stop()

		s, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.ErrorIs(t, err, ownership.ErrWrongServer)
		require.Nil(t, s)
		require.Equal(t, 1, r.acquires)
		require.Empty(t, r.writes)
		require.Equal(t, []int64{100}, r.releases)
		require.True(t, r.node.Valid())
	})

	t.Run("reservation_doc_resumes_on_server7", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{doc: bson.M{"id": int64(17), "version": int64(0), "sid": int64(0), "server_version": "", "modules": bson.M{}, "initializing": true}}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
		defer stop()

		s, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.NoError(t, err)
		require.True(t, s.Valid())
		require.Equal(t, int64(7), r.doc["sid"])
		require.Equal(t, false, r.doc["initializing"])
	})

	t.Run("default_persister_uses_server1", func(t *testing.T) {
		t.Parallel()
		r := new(sidTestRepo)
		p, born, err := newUserPersister(t.Context(), domain.NewUserDomain(r), 18, true)
		require.NoError(t, err)
		require.True(t, born)
		require.NoError(t, p.Save(t.Context()))
		require.NoError(t, p.Release(t.Context()))
		require.Equal(t, int64(1), r.doc["sid"])
	})
}

func TestPlayerSIDConcurrentFirstConnectAndUnknownRelease(t *testing.T) {
	t.Parallel()

	t.Run("concurrent_cold_wrong_doc_single_acquire_and_release", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := &sidTestRepo{
				doc:          committedPlayerWithSID(t, 1),
				acquireBlock: make(chan struct{}),
				acquireHit:   make(chan struct{}, 1),
			}
			m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
			defer stop()

			const callers = 8
			errs := make([]error, callers)
			var wg sync.WaitGroup
			for i := range callers {
				wg.Go(func() {
					_, errs[i] = m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
				})
			}
			<-r.acquireHit
			// Wait until the leader is blocked in Acquire and all 7 followers
			// are durably blocked on the shared flight before unblocking.
			synctest.Wait()
			close(r.acquireBlock)
			wg.Wait()

			for _, err := range errs {
				require.ErrorIs(t, err, ownership.ErrWrongServer)
			}
			require.Equal(t, 1, r.acquires)
			require.Empty(t, r.writes)
			require.Equal(t, []int64{100}, r.releases)
			require.True(t, r.node.Valid())
		})
	})

	t.Run("cold_wrong_doc_release_unknown_retires_node", func(t *testing.T) {
		t.Parallel()
		r := &sidTestRepo{
			doc:        committedPlayerWithSID(t, 1),
			releaseErr: ownership.ErrUnknown,
		}
		m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
		defer stop()

		_, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
		require.ErrorIs(t, err, ownership.ErrWrongServer)
		require.ErrorIs(t, err, ownership.ErrUnknown)
		require.False(t, r.node.Valid())
		require.Equal(t, 1, m.DrainReport().Unknown)
	})
}

func TestPlayerSIDHotWrongAttachPreservesActiveSessionAndWork(t *testing.T) {
	t.Parallel()

	r := new(sidTestRepo)
	m, stop := NewManagerWithSID(slog.Default(), &r.node, domain.NewUserDomain(r), startup.ServerID(7))
	defer stop()

	active, err := m.Connect(gateWithSID(t.Context(), "7"), 17, NewResponser(mockSendFunc))
	require.NoError(t, err)
	require.True(t, active.Valid())

	for _, badSID := range []string{"1", "0", "-7", "+7", "07", ""} {
		badSession, badErr := m.Connect(gateWithSID(t.Context(), badSID), 17, NewResponser(mockSendFunc))
		require.ErrorIs(t, badErr, ownership.ErrWrongServer)
		require.Nil(t, badSession)
	}

	// Active session must remain open and able to finish gameplay/delivery work.
	require.True(t, active.Valid())
	select {
	case <-active.Done():
		t.Fatal("active session unexpectedly closed by cross-server connect")
	default:
	}

	var savedName string
	require.NoError(t, active.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(Context).User()
		u.Basic().Name = "still-alive"
		c.ChangedImmediately()
		savedName = u.Basic().Name
		return nil
	}))
	require.Equal(t, "still-alive", savedName)
	require.Equal(t, 1, r.acquires)
	require.Equal(t, int64(7), r.doc["sid"])
}
