package life

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

type contractState struct {
	items []string
}

type contractPlayer struct {
	id         int64
	valid      bool
	state      *contractState
	saveErr    error
	releaseErr error
	onSave     func()
	events     []string
	saved      [][]string
}

func newContractPlayer(id int64) *contractPlayer {
	return &contractPlayer{
		id:    id,
		valid: true,
		state: &contractState{},
	}
}

func (p *contractPlayer) ID() int64 { return p.id }
func (*contractPlayer) Token() ownership.Token {
	return ownership.Token{Epoch: 1, BootID: "boot", ActivationID: "act"}
}
func (p *contractPlayer) Valid() bool       { return p.valid }
func (p *contractPlayer) UnsafeObject() any { return p.state }

func (p *contractPlayer) Save(context.Context) error {
	if p.onSave != nil {
		p.onSave()
	}
	p.events = append(p.events, "save")
	if p.saveErr != nil {
		return p.saveErr
	}
	p.saved = append(p.saved, slices.Clone(p.state.items))
	return nil
}

func (p *contractPlayer) Release(context.Context) error {
	p.events = append(p.events, "release")
	return p.releaseErr
}

func newContractWorker(p Persistent) *Worker {
	return &Worker{
		mgr:    &Manager{newContext: NewContext, log: slog.Default()},
		p:      p,
		events: make(chan job, 8),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

func newChangeJob(t *testing.T, item string, immediate bool) (job, <-chan error) {
	t.Helper()
	done := make(chan error, 1)
	j := job{
		ctx: t.Context(),
		f: func(c Context) error {
			if item != "" {
				s := c.UnsafeObject().(*contractState)
				s.items = append(s.items, item)
			}
			if immediate {
				c.ChangedImmediately()
			} else {
				c.Changed()
			}
			return nil
		},
		done: done,
	}
	return j, done
}

func requireDoneNoErr(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err)
	default:
		t.Fatal("expected job.done notification")
	}
}

func TestWorkerMapSwapConservesPointersAndQuiescentCount(t *testing.T) {
	t.Parallel()

	const (
		key     = int64(42)
		rounds  = 64
		writers = 16
	)

	for range rounds {
		m := NewWorkerMap(WithShardCount(1))
		initial := &Worker{p: newContractPlayer(key)}
		require.Nil(t, m.Set(key, initial))
		require.Equal(t, 1, m.SimilarCount())

		candidates := make([]*Worker, writers)
		for i := range writers {
			candidates[i] = &Worker{p: newContractPlayer(key)}
		}

		olds := make([]*Worker, writers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(writers)
		for i := range writers {
			go func(idx int) {
				defer wg.Done()
				<-start
				olds[idx] = m.Set(key, candidates[idx])
			}(i)
		}
		close(start)
		wg.Wait()

		final := m.Get(key)
		require.NotNil(t, final)
		require.Equal(t, 1, m.SimilarCount())

		seen := make(map[*Worker]int, writers+1)
		for _, old := range olds {
			require.NotNil(t, old)
			seen[old]++
		}
		seen[final]++

		require.Len(t, seen, writers+1)
		require.Equal(t, 1, seen[initial])
		for _, w := range candidates {
			require.Equal(t, 1, seen[w])
		}

		// Late removeWorker calls for superseded pointers must not remove final or alter count.
		m.removeWorker(initial)
		for _, w := range candidates {
			if w != final {
				m.removeWorker(w)
			}
		}
		require.Same(t, final, m.Get(key))
		require.Equal(t, 1, m.SimilarCount())

		// Removing the active pointer clears the slot and restores count to zero.
		m.removeWorker(final)
		require.Nil(t, m.Get(key))
		require.Equal(t, 0, m.SimilarCount())

		// Duplicate removal of the same pointer is a no-op.
		m.removeWorker(final)
		require.Nil(t, m.Get(key))
		require.Equal(t, 0, m.SimilarCount())
	}
}

func TestWorkerMapConcurrentSwapAndRemoveQuiescentCount(t *testing.T) {
	t.Parallel()

	const (
		key      = int64(99)
		rounds   = 64
		writers  = 8
		removers = 8
	)

	for range rounds {
		m := NewWorkerMap(WithShardCount(1))
		require.Nil(t, m.Set(key, &Worker{p: newContractPlayer(key)}))

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(writers + removers)
		for range writers {
			w := &Worker{p: newContractPlayer(key)}
			go func(target *Worker) {
				defer wg.Done()
				<-start
				m.Set(key, target)
			}(w)
		}
		for range removers {
			go func() {
				defer wg.Done()
				<-start
				m.Remove(key)
			}()
		}
		close(start)
		wg.Wait()

		final := m.Get(key)
		if final != nil {
			require.Equal(t, 1, m.SimilarCount())
			m.removeWorker(final)
			require.Nil(t, m.Get(key))
			require.Equal(t, 0, m.SimilarCount())
		} else {
			require.Equal(t, 0, m.SimilarCount())
		}
	}
}

func TestWorkerCommitAndDrainOrder(t *testing.T) {
	t.Parallel()

	t.Run("coalesced immediate save precedes job done and clean drain skips save", func(t *testing.T) {
		t.Parallel()

		p := newContractPlayer(7)
		w := newContractWorker(p)

		// 1. Normal Changed marks dirty without saving immediately.
		j1, done1 := newChangeJob(t, "normal", false)
		require.NoError(t, w.execute(j1))
		requireDoneNoErr(t, done1)
		require.Empty(t, p.events)
		require.Empty(t, p.saved)
		require.True(t, w.dirty)

		// 2. Subsequent ChangedImmediately persists both changes before signaling done2.
		j2, done2 := newChangeJob(t, "immediate", true)
		saveChecked := false
		saveSawEarlyDone := false
		var earlyDoneErr error
		p.onSave = func() {
			saveChecked = true
			select {
			case err := <-done2:
				saveSawEarlyDone = true
				earlyDoneErr = err
			default:
			}
		}
		require.NoError(t, w.execute(j2))
		require.True(t, saveChecked)
		require.False(t, saveSawEarlyDone, "job.done signaled before Save completed: %v", earlyDoneErr)
		requireDoneNoErr(t, done2)
		require.Equal(t, []string{"save"}, p.events)
		require.Equal(t, [][]string{{"normal", "immediate"}}, p.saved)
		require.False(t, w.dirty)

		// 3. Clean drain after immediate commit must not save again, only release.
		p.onSave = nil
		require.NoError(t, w.drain())
		require.Equal(t, []string{"save", "release"}, p.events)
		require.Len(t, p.saved, 1)
	})

	t.Run("clean drain without changes only releases", func(t *testing.T) {
		t.Parallel()

		p := newContractPlayer(8)
		w := newContractWorker(p)

		require.NoError(t, w.drain())
		require.Equal(t, []string{"release"}, p.events)
		require.Empty(t, p.saved)
	})

	t.Run("dirty drain saves queued changes before release", func(t *testing.T) {
		t.Parallel()

		p := newContractPlayer(9)
		w := newContractWorker(p)

		j1, done1 := newChangeJob(t, "first", false)
		require.NoError(t, w.execute(j1))
		requireDoneNoErr(t, done1)

		jQueued, queuedDone := newChangeJob(t, "queued", false)
		w.events <- jQueued

		require.NoError(t, w.drain())
		requireDoneNoErr(t, queuedDone)
		require.Equal(t, []string{"save", "release"}, p.events)
		require.Equal(t, [][]string{{"first", "queued"}}, p.saved)
		require.False(t, w.dirty)
	})

	t.Run("save failure in execute skips done and save failure in drain skips release", func(t *testing.T) {
		t.Parallel()

		saveErr := errors.New("save failed")

		// Failure during ChangedImmediately in execute does not notify j.done.
		pExec := newContractPlayer(10)
		pExec.saveErr = saveErr
		wExec := newContractWorker(pExec)
		jExec, doneExec := newChangeJob(t, "", true)
		err := wExec.execute(jExec)
		require.ErrorIs(t, err, saveErr)
		require.Empty(t, doneExec)
		require.Equal(t, []string{"save"}, pExec.events)
		require.True(t, wExec.dirty)

		// Failure during dirty drain returns saveErr and does not call Release.
		pDrain := newContractPlayer(11)
		wDrain := newContractWorker(pDrain)
		jDirty, doneDirty := newChangeJob(t, "dirty", false)
		require.NoError(t, wDrain.execute(jDirty))
		requireDoneNoErr(t, doneDirty)

		pDrain.saveErr = saveErr
		err = wDrain.drain()
		require.ErrorIs(t, err, saveErr)
		require.Equal(t, []string{"save"}, pDrain.events)
		require.True(t, wDrain.dirty)
	})
}
