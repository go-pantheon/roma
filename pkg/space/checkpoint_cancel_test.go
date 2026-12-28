package space

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

// The room actor serializes the store calls. Each barrier is armed only after
// the initial Bind and Request, and the test inspects it at synctest.Wait.
type checkpointQueueStore struct {
	token     ownership.Token
	state     State
	onValid   func()
	onProject func()
	saveGate  chan struct{}
	saves     int
	releases  int
}

func (s *checkpointQueueStore) Acquire(context.Context, int64, bool) (ownership.Token, State, error) {
	return s.token, s.state.clone(), nil
}

func (s *checkpointQueueStore) Valid(token ownership.Token) bool {
	if s.onValid != nil {
		s.onValid()
	}
	return token == s.token && s.releases == 0
}

func (s *checkpointQueueStore) Project(context.Context, ownership.Token, State) {
	if s.onProject != nil {
		s.onProject()
	}
}

func (s *checkpointQueueStore) Save(ctx context.Context, token ownership.Token, next State) error {
	s.saves++
	<-s.saveGate
	if err := ctx.Err(); err != nil {
		return err
	}
	if token != s.token || next.ID != s.state.ID || next.Version != s.state.Version {
		return ownership.ErrFenced
	}
	s.state = next.clone()
	s.state.Version++
	return nil
}

func (s *checkpointQueueStore) Release(_ context.Context, id int64, token ownership.Token, version int64) error {
	if token != s.token || id != s.state.ID || version != s.state.Version {
		return ownership.ErrFenced
	}
	s.releases++
	return nil
}

func TestCheckpointCancelFreesBindSlot(t *testing.T) {
	t.Parallel()
	for name, queued := range map[string]bool{"busy_retry": false, "already_queued": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { checkCheckpointBindSlot(t, queued) })
		})
	}
}

func checkCheckpointBindSlot(t *testing.T, queued bool) {
	t.Helper()
	ctx := t.Context()
	store := &checkpointQueueStore{
		token:    ownership.Token{BootID: "boot", Epoch: 1, ActivationID: "first"},
		state:    New(42, 1, 4, 1),
		saveGate: make(chan struct{}),
	}
	r := NewRuntime(store, func(_ int64, err error) { t.Errorf("unexpected checkpoint report: %v", err) })
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	finishSave := sync.OnceFunc(func() { close(store.saveGate) })
	defer func() {
		resume()
		finishSave()
		synctest.Wait()
		require.NoError(t, r.Stop(ctx))
		require.Equal(t, 1, store.releases)
	}()

	a, err := r.Bind(ctx, 42, false)
	require.NoError(t, err)
	_, err = r.Execute(ctx, a, Command{ID: 42, Actor: 2, Action: Request}, 2)
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)

	entered := make(chan struct{})
	hold := sync.OnceFunc(func() {
		close(entered)
		<-gate
	})
	created := make(chan error, 1)
	reads := make(chan error, 63)
	read := func() {
		_, err := r.LoadDetail(ctx, a, 1)
		reads <- err
	}
	waiters := 63
	if queued {
		// Hold the first reader before its deadline check. The timer can
		// enter the queue, but cannot get ahead of this reader.
		store.onValid = hold
		go read()
		waiters--
	} else {
		// Retrying the same Create projects again without a second write.
		store.onProject = hold
		go func() {
			_, err := r.Execute(ctx, a, Command{ID: 42, Actor: 1, Kind: 4, Action: Create}, 3)
			created <- err
		}()
	}
	synctest.Wait()
	select {
	case <-entered:
	default:
		t.Fatal("actor missed the pre-deadline barrier")
	}
	for range waiters {
		go read()
	}
	synctest.Wait()
	require.EqualValues(t, 63, a.readers.Load())
	require.Empty(t, reads)

	type binding struct {
		a   *Activation
		err error
	}
	bind := func() <-chan binding {
		result := make(chan binding, 1)
		go func() {
			b, err := r.Bind(ctx, 42, false)
			result <- binding{b, err}
		}()
		synctest.Wait()
		return result
	}
	time.Sleep(51 * time.Millisecond)
	synctest.Wait()
	// At 101ms either Create or the waiting timer occupies slot 64.
	select {
	case full := <-bind():
		require.ErrorIs(t, full.err, actor.ErrBusy)
	default:
		t.Fatal("expected a full room queue before takeover")
	}
	resume()
	synctest.Wait()
	require.Equal(t, 1, store.saves)
	if !queued {
		require.Len(t, created, 1)
		require.NoError(t, <-created)
		// Cross the retry at 110ms while Save still holds the actor.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
	}
	require.EqualValues(t, 63, a.readers.Load())
	waiting := bind()
	select {
	case early := <-waiting:
		t.Fatalf("Bind must queue while the reader saves, got %v", early.err)
	default:
	}

	finishSave()
	synctest.Wait()
	require.Len(t, reads, 63)
	require.Len(t, waiting, 1)
	for range 63 {
		require.NoError(t, <-reads)
	}
	b := <-waiting
	require.NoError(t, b.err)
	require.Same(t, a, b.a)
	require.Equal(t, 1, store.saves)
	require.EqualValues(t, 2, store.state.Version)
	require.Equal(t, []int64{2}, store.state.Requests)
	r.Unbind(b.a)
	r.Unbind(a)
}
