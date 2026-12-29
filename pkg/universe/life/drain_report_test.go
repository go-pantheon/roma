package life

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestDrainUnknownWithOwnershipLoss(t *testing.T) {
	t.Parallel()
	for _, loss := range []error{ownership.ErrFenced, ownership.ErrClosed} {
		t.Run(loss.Error(), func(t *testing.T) {
			t.Parallel()
			node := new(retirementNode)
			failure := errors.Join(loss, fmt.Errorf("release: %w", ownership.ErrUnknown))
			p := &retirementPlayer{id: 17, releaseErr: failure}
			m, stop := NewManager(slog.Default(), node, nil, NewContext,
				func(context.Context, int64, bool) (Persistent, bool, error) { return p, false, nil })
			_, err := m.worker(t.Context(), 17, nil, false)
			require.NoError(t, err)
			require.ErrorIs(t, stop(), failure)
			require.False(t, node.Valid())
			require.Equal(t, 1, p.releases)
			require.Equal(t, DrainReport{First: failure, Unknown: 1, Complete: true}, m.DrainReport())
		})
	}
}

func TestDrainReportAcrossStopTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := errors.New("release failed")
		one, resumeOne := newIdlePlayer(t, retirementPlayer{id: 1, releaseErr: first})
		two, resumeTwo := newIdlePlayer(t, retirementPlayer{id: 2, releaseErr: fmt.Errorf("release: %w", ownership.ErrUnknown)})
		m, stop := NewManager(slog.Default(), new(retirementNode), nil, NewContext,
			func(_ context.Context, id int64, _ bool) (Persistent, bool, error) {
				if id == 1 {
					return one, false, nil
				}
				return two, false, nil
			})
		defer func() { _ = stop() }()
		defer resumeOne()
		defer resumeTwo()
		for _, id := range []int64{1, 2, 1} {
			_, err := m.worker(t.Context(), id, nil, false)
			require.NoError(t, err)
		}
		require.Equal(t, DrainReport{Pending: 2}, m.DrainReport())
		results := make(chan error, 4)
		for range cap(results) {
			go func() { results <- m.Stop(t.Context()) }()
		}
		synctest.Wait()
		require.Equal(t, 1, one.releases)
		require.Equal(t, 1, two.releases)
		resumeOne()
		synctest.Wait()
		short, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		require.ErrorIs(t, m.Stop(short), context.DeadlineExceeded)
		require.Equal(t, DrainReport{First: first, Pending: 1}, m.DrainReport())
		require.Empty(t, results)
		resumeTwo()
		for range cap(results) {
			require.ErrorIs(t, <-results, first)
		}
		require.ErrorIs(t, stop(), first)
		require.Equal(t, DrainReport{First: first, Unknown: 1, Complete: true}, m.DrainReport())
		require.Equal(t, 1, two.releases)
	})
}

func TestDrainReportColdFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newColdAdmission(t, nil)
		gate := make(chan struct{})
		resume := sync.OnceFunc(func() { close(gate) })
		defer resume()
		failure := fmt.Errorf("acquire: %w", ownership.ErrUnknown)
		f.stopErr = failure
		f.m.newPersister = func(context.Context, int64, bool) (Persistent, bool, error) {
			<-gate
			return nil, false, failure
		}
		leader := f.connect(coldGate(t, "leader"), nil)
		require.Zero(t, f.m.DrainReport())
		f.offerSlot()
		follower := f.connect(coldGate(t, "follower"), nil)
		require.Equal(t, DrainReport{Pending: 1}, f.m.DrainReport())
		resume()
		expectColdFailure(t, leader, failure)
		expectColdFailure(t, follower, failure)
		require.Equal(t, DrainReport{First: failure, Unknown: 1}, f.m.DrainReport())
		require.ErrorIs(t, f.m.Stop(t.Context()), failure)
		require.Equal(t, DrainReport{First: failure, Unknown: 1, Complete: true}, f.m.DrainReport())
	})
}

func TestDrainReportAbortedLoad(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"panic", "goexit", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			m, stop := NewManager(slog.Default(), new(retirementNode), nil, NewContext,
				func(context.Context, int64, bool) (Persistent, bool, error) {
					switch mode {
					case "panic":
						panic("load aborted")
					case "goexit":
						runtime.Goexit()
					}
					return nil, false, ownership.ErrMissing
				})
			ended := make(chan any, 1)
			go func() {
				defer func() { ended <- recover() }()
				_, err := m.worker(t.Context(), 17, nil, false)
				if mode != "ordinary" || !errors.Is(err, ownership.ErrMissing) {
					t.Errorf("unexpected load return: %v", err)
				}
			}()
			if mode == "panic" {
				require.Equal(t, "load aborted", <-ended)
			} else {
				require.Nil(t, <-ended)
			}
			require.Zero(t, m.DrainReport())
			require.NoError(t, stop())
			require.Equal(t, DrainReport{Complete: true}, m.DrainReport())
		})
	}
}

func TestDrainReportWaitsForAdmissionSnapshot(t *testing.T) {
	t.Parallel()
	m, stop := NewManager(slog.Default(), new(retirementNode), nil, NewContext, nil)
	m.admission.RLock()
	m.shutdown()
	report := m.DrainReport()
	m.admission.RUnlock()
	require.Zero(t, report)
	require.NoError(t, stop())
	require.Equal(t, DrainReport{Complete: true}, m.DrainReport())
}

type blockingMatchError struct {
	entered chan struct{}
	resume  chan struct{}
}

func (*blockingMatchError) Error() string { return "release outcome pending" }

func (e *blockingMatchError) Is(target error) bool {
	if target != ownership.ErrUnknown {
		return false
	}
	close(e.entered)
	<-e.resume
	return true
}

func TestDrainReportDuringErrorMatching(t *testing.T) {
	t.Parallel()
	failure := &blockingMatchError{entered: make(chan struct{}), resume: make(chan struct{})}
	p := &retirementPlayer{id: 17, releaseErr: failure}
	m, stop := NewManager(slog.Default(), new(retirementNode), nil, NewContext,
		func(context.Context, int64, bool) (Persistent, bool, error) { return p, false, nil })
	resume := sync.OnceFunc(func() { close(failure.resume) })
	defer resume()
	_, err := m.worker(t.Context(), 17, nil, false)
	require.NoError(t, err)
	m.shutdown()
	select {
	case <-failure.entered:
	case <-time.After(time.Second):
		t.Fatal("release error was not matched")
	}
	result := make(chan DrainReport, 1)
	go func() { result <- m.DrainReport() }()
	select {
	case got := <-result:
		require.Equal(t, DrainReport{Pending: 1}, got)
	case <-time.After(time.Second):
		t.Fatal("error matching blocked the report")
	}
	resume()
	require.ErrorIs(t, stop(), failure)
	require.Equal(t, DrainReport{First: failure, Unknown: 1, Complete: true}, m.DrainReport())
}
