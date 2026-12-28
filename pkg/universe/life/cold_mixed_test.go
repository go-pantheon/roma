package life

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
	"github.com/stretchr/testify/require"
)

type mixedColdCase struct {
	name          string
	connectFirst  bool
	cancelConnect bool
	missing       bool
	lateCancel    bool
}

func TestColdMixedCancellation(t *testing.T) {
	t.Parallel()
	for _, tc := range []mixedColdCase{
		{name: "Connect leader canceled", connectFirst: true, cancelConnect: true},
		{name: "Connect cannot grant creation to Execute", connectFirst: true, cancelConnect: true, missing: true},
		{name: "Execute leader canceled", missing: true},
		{name: "Execute follower canceled", connectFirst: true},
		{name: "Connect follower canceled", cancelConnect: true},
		{name: "Execute loader canceled at publication", cancelConnect: true, lateCancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tc.run)
		})
	}
}

type mixedColdPlayer struct {
	retirementPlayer
	cancelOnValid context.CancelFunc
}

func (p *mixedColdPlayer) Valid() bool {
	if p.cancelOnValid != nil {
		p.cancelOnValid()
	}
	return p.retirementPlayer.Valid()
}

func (tc mixedColdCase) run(t *testing.T) {
	const uid = int64(101)
	gate, cancelGate := context.WithCancel(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, "gate"))
	defer cancelGate()
	svc, cancelSvc := context.WithCancel(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_SVC, uid, "svc"))
	defer cancelSvc()

	node := new(retirementNode)
	p := &mixedColdPlayer{retirementPlayer: retirementPlayer{id: uid}}
	var creates []bool
	m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(ctx context.Context, id int64, create bool) (Persistent, bool, error) {
		creates = append(creates, create)
		if id != uid || create != IsGateContext(ctx) || !create && !IsSvcContext(ctx) {
			return nil, false, ownership.ErrEnvelope
		}
		if tc.missing && !create {
			return nil, false, ownership.ErrMissing
		}
		return p, tc.missing, nil
	})
	defer func() { require.NoError(t, cleanup()) }()
	m.RegisterOnLoadEvent(func(c Context) error {
		if tc.lateCancel {
			// The final validity check follows load's cancellation check, before publication.
			p.cancelOnValid = cancelSvc
		}
		return c.Push(1, 1, uid, nil)
	})
	for range cap(m.cold) {
		m.cold <- struct{}{}
	}

	gr, sr := new(recordingResponder), new(recordingResponder)
	var session *Session
	connected, executed := make(chan error, 1), make(chan error, 1)
	connect := func() {
		var err error
		session, err = m.Connect(gate, uid, gr)
		connected <- err
	}
	execute := func() {
		executed <- m.Execute(svc, uid, sr, func(c Context) error {
			if tc.lateCancel && svc.Err() == nil {
				t.Error("offline job started before cancellation")
			}
			c.Changed()
			return c.Push(1, 2, uid, nil)
		})
	}
	first, second := connect, execute
	if !tc.connectFirst {
		first, second = execute, connect
	}
	go first()
	synctest.Wait()
	go second()
	synctest.Wait()
	require.Empty(t, connected)
	require.Empty(t, executed)

	if tc.cancelConnect {
		cancelGate()
	} else {
		cancelSvc()
	}
	synctest.Wait()
	require.Empty(t, creates)
	if tc.cancelConnect {
		require.Empty(t, executed)
	} else {
		require.Empty(t, connected)
	}
	<-m.cold
	synctest.Wait()
	require.Len(t, connected, 1)
	require.Len(t, executed, 1)
	require.Len(t, m.cold, cap(m.cold)-1)
	require.Equal(t, []bool{!tc.cancelConnect}, creates)
	gatePushes, _ := gr.snapshot()
	svcPushes, _ := sr.snapshot()
	if tc.cancelConnect {
		require.ErrorIs(t, <-connected, context.Canceled)
		require.Nil(t, session)
		require.Empty(t, gatePushes)
		tc.checkExecute(t, svc, <-executed, svcPushes)
	} else {
		require.Empty(t, svcPushes)
		require.ErrorIs(t, <-executed, context.Canceled)
		require.NoError(t, <-connected)
		require.Equal(t, []int32{1}, gatePushes)
		require.NotNil(t, session)
		require.True(t, session.Valid())
		require.Zero(t, p.releases)
		require.NoError(t, session.Call(func(c Context, _ *ownership.Window) error {
			c.Changed()
			return nil
		}))
		session.Close()
		time.Sleep(constants.WorkerReconnectGrace + constants.WorkerSecondTickDuration)
		synctest.Wait()
	}

	// Check before Manager.Stop can reclaim an orphaned offline worker.
	require.Nil(t, m.workers.Get(uid))
	require.True(t, node.Valid())
	if tc.missing && tc.cancelConnect {
		require.Zero(t, p.saves)
		require.Zero(t, p.releases)
		return
	}
	require.Equal(t, 1, p.releases)
	if tc.missing {
		require.Equal(t, 2, p.saves)
	} else {
		require.Equal(t, 1, p.saves)
	}
}

func (tc mixedColdCase) checkExecute(t *testing.T, svc context.Context, err error, pushes []int32) {
	t.Helper()
	if tc.missing {
		require.ErrorIs(t, err, ownership.ErrMissing)
		require.Empty(t, pushes)
		return
	}
	if tc.lateCancel {
		require.ErrorIs(t, svc.Err(), context.Canceled)
		// Stop can observe either completion or cancellation after the offline job.
		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
	} else {
		require.NoError(t, err)
	}
	require.Equal(t, []int32{1, 2}, pushes)
}
