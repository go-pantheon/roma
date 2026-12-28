package life

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type recordingResponder struct {
	mu      sync.Mutex
	pushes  []int32
	replies int
}

func (r *recordingResponder) Push(_ int32, seq int32, _ int64, _ proto.Message) error {
	r.mu.Lock()
	r.pushes = append(r.pushes, seq)
	r.mu.Unlock()
	return nil
}

func (r *recordingResponder) Reply(xnet.TunnelMessage) error {
	r.mu.Lock()
	r.replies++
	r.mu.Unlock()
	return nil
}

func (r *recordingResponder) snapshot() ([]int32, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pushes), r.replies
}

func sessionCtx(t *testing.T, status intrav1.OnlineStatus, uid int64, referer string) context.Context {
	t.Helper()
	uidStr := strconv.FormatInt(uid, 10)
	return xcontext.AppendToServerContext(
		t.Context(),
		xcontext.CtxStatus, strconv.FormatInt(int64(status), 10),
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxGateReferer, referer,
	)
}

func newRefererTestManager(t *testing.T) (*Manager, func()) {
	t.Helper()
	node := new(retirementNode)
	m, cleanup := NewManager(slog.Default(), node, nil, NewContext, func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
		return &retirementPlayer{id: id}, false, nil
	})
	return m, func() {
		require.NoError(t, cleanup())
	}
}

func TestWorkerRefererFollowsSessionLifecycle(t *testing.T) {
	t.Parallel()

	const (
		uid   = int64(101)
		gate1 = "10.0.1.11:9100#1"
		gate2 = "10.0.1.22:9100#2"
		gate3 = "10.0.1.33:9100#3"
	)

	m, cleanup := newRefererTestManager(t)
	defer cleanup()

	ctx1 := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate1)
	w, err := m.worker(ctx1, uid, nil, true)
	require.NoError(t, err)
	require.Empty(t, w.Referer(), "cold-loaded worker without attached session must have empty referer")

	s1, err := m.Connect(ctx1, uid, &recordingResponder{})
	require.NoError(t, err)
	require.Same(t, w, s1.w)
	require.Equal(t, gate1, w.Referer())

	ctx2 := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate2)
	s2, err := m.Connect(ctx2, uid, &recordingResponder{})
	require.NoError(t, err)
	require.Same(t, w, s2.w)
	<-s1.Done()
	require.Equal(t, gate2, w.Referer())

	// Closing the superseded session must not clear the active session or its referer.
	s1.Close()
	require.True(t, s2.Valid())
	require.Equal(t, gate2, w.Referer())

	// Closing the active session clears the referer during the idle reconnect window.
	s2.Close()
	<-s2.Done()
	require.Empty(t, w.Referer())

	// Reconnecting during idle grace attaches a new referer; Stop clears it.
	ctx3 := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate3)
	s3, err := m.Connect(ctx3, uid, &recordingResponder{})
	require.NoError(t, err)
	require.Same(t, w, s3.w)
	require.Equal(t, gate3, w.Referer())

	require.NoError(t, w.Stop(t.Context()))
	<-s3.Done()
	<-w.WaitStopped()
	require.Empty(t, w.Referer())
}

func TestWorkerRefererQueuedJobKeepsOriginAcrossReconnect(t *testing.T) {
	t.Parallel()

	const (
		uid   = int64(102)
		gate1 = "10.0.2.11:9100#1"
		gate2 = "10.0.2.22:9100#2"
	)

	m, cleanup := newRefererTestManager(t)
	defer cleanup()

	r1 := &recordingResponder{}
	r2 := &recordingResponder{}
	s1, err := m.Connect(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate1), uid, r1)
	require.NoError(t, err)
	w := s1.w

	enqueued := make(chan struct{})
	release := make(chan struct{})
	queuedDone := make(chan error, 1)
	var queuedCtxReferer, queuedWorkerReferer string

	callErr := make(chan error, 1)
	go func() {
		callErr <- s1.Call(func(c Context, _ *ownership.Window) error {
			emitErr := c.EmitEventFunc(func(qc Context) error {
				queuedCtxReferer = xcontext.GateReferer(qc)
				queuedWorkerReferer = w.Referer()
				if err := qc.Push(1, 7, uid, nil); err != nil {
					queuedDone <- err
					return nil
				}
				queuedDone <- qc.Reply(nil)
				return nil
			})
			close(enqueued)
			if emitErr != nil {
				return emitErr
			}
			<-release
			return nil
		})
	}()

	<-enqueued

	// Reconnect to gate2 and close the superseded session before the queued job executes.
	s2, err := m.Connect(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate2), uid, r2)
	require.NoError(t, err)
	require.Same(t, w, s2.w)
	<-s1.Done()
	s1.Close()
	require.Equal(t, gate2, w.Referer())

	close(release)
	require.NoError(t, <-callErr)
	require.NoError(t, <-queuedDone)

	require.Equal(t, gate1, queuedCtxReferer)
	require.Equal(t, gate2, queuedWorkerReferer)
	r1Pushes, r1Replies := r1.snapshot()
	r2Pushes, r2Replies := r2.snapshot()
	require.Equal(t, []int32{7}, r1Pushes)
	require.Equal(t, 1, r1Replies)
	require.Empty(t, r2Pushes)
	require.Zero(t, r2Replies)

	// New work on s2 uses gate2 and r2.
	var s2CtxReferer string
	require.NoError(t, s2.Call(func(c Context, _ *ownership.Window) error {
		s2CtxReferer = xcontext.GateReferer(c)
		return c.Push(1, 9, uid, nil)
	}))
	require.Equal(t, gate2, s2CtxReferer)
	r2Pushes, r2Replies = r2.snapshot()
	require.Equal(t, []int32{9}, r2Pushes)
	require.Zero(t, r2Replies)
}

func TestWorkerRefererQueuedJobKeepsOriginAcrossClose(t *testing.T) {
	t.Parallel()

	const (
		uid  = int64(103)
		gate = "10.0.3.11:9100#1"
	)

	m, cleanup := newRefererTestManager(t)
	defer cleanup()

	r := &recordingResponder{}
	s, err := m.Connect(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gate), uid, r)
	require.NoError(t, err)
	w := s.w

	enqueued := make(chan struct{})
	release := make(chan struct{})
	queuedDone := make(chan error, 1)
	var postCloseCtxReferer, postCloseWorkerReferer string

	callErr := make(chan error, 1)
	go func() {
		callErr <- s.Call(func(c Context, _ *ownership.Window) error {
			emitErr := c.EmitEventFunc(func(qc Context) error {
				postCloseCtxReferer = xcontext.GateReferer(qc)
				postCloseWorkerReferer = w.Referer()
				queuedDone <- qc.Push(1, 11, uid, nil)
				return nil
			})
			close(enqueued)
			if emitErr != nil {
				return emitErr
			}
			<-release
			return nil
		})
	}()

	<-enqueued
	s.Close()
	<-s.Done()
	require.Empty(t, w.Referer())

	close(release)
	require.NoError(t, <-callErr)
	require.NoError(t, <-queuedDone)

	require.Equal(t, gate, postCloseCtxReferer)
	require.Empty(t, postCloseWorkerReferer)
	pushes, replies := r.snapshot()
	require.Equal(t, []int32{11}, pushes)
	require.Zero(t, replies)
}

func TestWorkerRefererUnboundExecute(t *testing.T) {
	t.Parallel()

	const (
		uid     = int64(104)
		execRef = "10.0.4.11:9100#exec"
	)

	m, cleanup := newRefererTestManager(t)
	defer cleanup()

	rExec := &recordingResponder{}
	execCtx := sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_DEV, uid, execRef)
	var gotWorkerReferer, gotCtxReferer string
	var w *Worker

	err := m.Execute(execCtx, uid, rExec, func(c Context) error {
		w = m.workers.Get(uid)
		if w != nil {
			gotWorkerReferer = w.Referer()
		}
		gotCtxReferer = xcontext.GateReferer(c)
		return c.Push(1, 13, uid, nil)
	})
	require.NoError(t, err)
	require.NotNil(t, w)
	require.Empty(t, gotWorkerReferer)
	require.Equal(t, execRef, gotCtxReferer)
	require.Empty(t, w.Referer())
	pushes, replies := rExec.snapshot()
	require.Equal(t, []int32{13}, pushes)
	require.Zero(t, replies)
}

func TestWorkerRefererConcurrentAccess(t *testing.T) {
	t.Parallel()

	const uid = int64(105)
	gates := []string{"10.0.5.1:9100#1", "10.0.5.2:9100#2", "10.0.5.3:9100#3"}
	allowed := map[string]bool{"": true}
	for _, g := range gates {
		allowed[g] = true
	}

	m, cleanup := newRefererTestManager(t)
	defer cleanup()

	first, err := m.Connect(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, gates[0]), uid, &recordingResponder{})
	require.NoError(t, err)
	w := first.w

	stopRead := make(chan struct{})
	unexpected := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopRead:
				return
			default:
				ref := w.Referer()
				if !allowed[ref] {
					select {
					case unexpected <- ref:
					default:
					}
					return
				}
			}
		}
	}()

	prev := first
	for i := range 24 {
		g := gates[i%len(gates)]
		next, err := m.Connect(sessionCtx(t, intrav1.OnlineStatus_ONLINE_STATUS_GATE, uid, g), uid, &recordingResponder{})
		require.NoError(t, err)
		prev.Close()
		prev = next
	}
	prev.Close()
	require.NoError(t, w.Stop(t.Context()))
	close(stopRead)
	wg.Wait()

	select {
	case bad := <-unexpected:
		t.Fatalf("unexpected referer value: %q", bad)
	default:
	}
	require.Empty(t, w.Referer())
}
