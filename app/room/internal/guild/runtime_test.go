package guild

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/actor"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type fakeNode struct {
	bootID  string
	retired atomic.Bool
}

func newFakeNode(bootID string) *fakeNode { return &fakeNode{bootID: bootID} }
func (n *fakeNode) BootID() string        { return n.bootID }
func (n *fakeNode) Valid() bool           { return !n.retired.Load() }
func (n *fakeNode) Retire()               { n.retired.Store(true) }
func (n *fakeNode) Alive(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return n.Valid() && id == n.bootID, nil
}

// memoryStore mimics the generalized demo/test Store contract:
// Acquire returns BSON containing _id, version, closed, and saved fields
// without requiring an ownership metadata subdocument in raw.
type memoryStore struct {
	node ownership.Node

	mu         sync.Mutex
	docs       map[int64]bson.M
	held       map[int64]ownership.Token
	epochs     map[int64]int64
	acquires   int
	saves      int
	releases   int
	releaseLog []int64

	onSave    func(ctx context.Context, id int64, version int64, set bson.M) error
	onRelease func(ctx context.Context, id int64, t ownership.Token, version int64) error
}

func newMemoryStore(node ownership.Node) *memoryStore {
	return &memoryStore{
		node:   node,
		docs:   make(map[int64]bson.M),
		held:   make(map[int64]ownership.Token),
		epochs: make(map[int64]int64),
	}
}

func (s *memoryStore) validLocked(t ownership.Token) bool {
	if !s.node.Valid() || t == (ownership.Token{}) {
		return false
	}
	for _, cur := range s.held {
		if cur == t {
			return true
		}
	}
	return false
}

func (s *memoryStore) Acquire(ctx context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	if err := ctx.Err(); err != nil {
		return ownership.Token{}, nil, err
	}
	if id <= 0 {
		return ownership.Token{}, nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	doc, exists := s.docs[id]
	if !exists {
		if create == nil {
			return ownership.Token{}, nil, ownership.ErrMissing
		}
		doc = maps.Clone(create)
		doc["_id"] = id
		s.docs[id] = doc
	}
	if closed, _ := doc["closed"].(bool); closed {
		raw, _ := bson.Marshal(doc)
		return ownership.Token{}, raw, ownership.ErrClosed
	}
	if cur, ok := s.held[id]; ok {
		return ownership.Token{}, nil, &ownership.OwnedError{BootID: cur.BootID}
	}
	s.epochs[id]++
	tok := ownership.Token{
		Epoch:        s.epochs[id],
		BootID:       s.node.BootID(),
		ActivationID: rand.Text(),
	}
	s.held[id] = tok
	s.acquires++
	raw, err := bson.Marshal(doc)
	if err != nil {
		return ownership.Token{}, nil, err
	}
	return tok, raw, nil
}

func (s *memoryStore) Valid(t ownership.Token) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validLocked(t)
}

func (s *memoryStore) Save(ctx context.Context, id int64, t ownership.Token, version int64, set bson.M) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	hook := s.onSave
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, id, version, set); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() || s.held[id] != t {
		return ownership.ErrFenced
	}
	doc, ok := s.docs[id]
	if !ok {
		return ownership.ErrMissing
	}
	if closed, _ := doc["closed"].(bool); closed {
		return ownership.ErrClosed
	}
	curV, _ := doc["version"].(int64)
	if curV != version {
		return ownership.ErrFenced
	}
	next := maps.Clone(doc)
	for k, v := range set {
		next[k] = v
	}
	next["version"] = version + 1
	s.docs[id] = next
	s.saves++
	return nil
}

func (s *memoryStore) Release(ctx context.Context, id int64, t ownership.Token, version int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	hook := s.onRelease
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, id, t, version); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() || s.held[id] != t {
		return ownership.ErrFenced
	}
	doc := s.docs[id]
	curV, _ := doc["version"].(int64)
	if curV != version {
		return ownership.ErrFenced
	}
	delete(s.held, id)
	s.releases++
	s.releaseLog = append(s.releaseLog, version)
	return nil
}

func (s *memoryStore) stats() (acquires, saves, releases int, releaseVersions []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int64, len(s.releaseLog))
	copy(out, s.releaseLog)
	return s.acquires, s.saves, s.releases, out
}

func TestGuildLifecycleSetupApproveRestoreAndIdleVersions(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		node := newFakeNode("boot-1")
		store := newMemoryStore(node)
		rt := New(store, node)

		// Non-create on missing guild -> ownership.ErrMissing without inserting any document
		_, err := rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrMissing)
		acquires, saves, releases, _ := store.stats()
		require.Equal(t, 0, acquires)
		require.Equal(t, 0, saves)
		require.Equal(t, 0, releases)

		// Phase 1: setup (leader 17/SID1, applicants 18/SID2 & 19/SID3)
		leaderBind, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		require.True(t, leaderBind.Valid())
		require.NotNil(t, leaderBind.Window())

		// Uncommitted v0 is invisible to non-create Bind
		_, err = rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrMissing)

		// Create -> v1
		raw, err := leaderBind.Execute(ctx, SeqCreate, []byte{1})
		require.NoError(t, err)
		rep := decodeReplyForTest(t, raw)
		require.Equal(t, CodeOK, rep.code)
		require.Equal(t, int64(1), rep.snapshotV)
		require.Equal(t, RoleLeader, rep.role)
		require.Equal(t, []Participant{{UID: 17, SID: 1}}, rep.members)
		require.Empty(t, rep.applicants)

		// Multiple bindings share the same activation and ownership token
		b18, err := rt.Bind(ctx, 72, 18, 2, false)
		require.NoError(t, err)
		b19, err := rt.Bind(ctx, 72, 19, 3, false)
		require.NoError(t, err)
		require.Equal(t, leaderBind.Token(), b18.Token())
		require.Same(t, leaderBind.Window(), b18.Window())
		require.Equal(t, leaderBind.Token(), b19.Token())

		// Visitor detail before apply -> empty lists, role=visitor
		raw, err = b18.Execute(ctx, SeqDetail, []byte{1})
		require.NoError(t, err)
		rep = decodeReplyForTest(t, raw)
		require.Equal(t, RoleVisitor, rep.role)
		require.Empty(t, rep.members)
		require.Empty(t, rep.applicants)

		// UID 18 applies (cross-SID 2) -> v2
		raw, err = b18.Execute(ctx, SeqApply, []byte{1})
		require.NoError(t, err)
		rep = decodeReplyForTest(t, raw)
		require.Equal(t, int64(2), rep.snapshotV)
		require.Equal(t, RoleApplicant, rep.role)
		require.Empty(t, rep.members)
		require.Empty(t, rep.applicants)

		// UID 19 applies (cross-SID 3) -> v3
		raw, err = b19.Execute(ctx, SeqApply, []byte{1})
		require.NoError(t, err)
		rep = decodeReplyForTest(t, raw)
		require.Equal(t, int64(3), rep.snapshotV)
		require.Equal(t, RoleApplicant, rep.role)

		// Unauthorized approve by UID 18 -> CodeForbidden, no write
		raw, err = b18.Execute(ctx, SeqApprove, approvePayload(18))
		require.NoError(t, err)
		require.Equal(t, []byte{1, CodeForbidden}, raw)

		// Duplicate create by UID 17 & duplicate apply by UID 18 -> idempotent OK, no write
		raw, err = leaderBind.Execute(ctx, SeqCreate, []byte{1})
		require.NoError(t, err)
		require.Equal(t, int64(3), decodeReplyForTest(t, raw).snapshotV)
		raw, err = b18.Execute(ctx, SeqApply, []byte{1})
		require.NoError(t, err)
		require.Equal(t, int64(3), decodeReplyForTest(t, raw).snapshotV)

		// Disconnect all bindings (double Close must be safe/idempotent)
		b18.Close()
		b18.Close()
		b19.Close()
		// Still held while leader stays connected
		time.Sleep(idleDelay + time.Second)
		synctest.Wait()
		_, _, releases, _ = store.stats()
		require.Equal(t, 0, releases)

		leaderBind.Close()
		time.Sleep(idleDelay)
		synctest.Wait()
		_, saves, releases, relVersions := store.stats()
		require.Equal(t, 3, saves)
		require.Equal(t, 1, releases)
		require.Equal(t, []int64{3}, relVersions)

		// Phase 2: approve (leader reconnects, approves offline UID 18 -> v4, approves 19 -> Full, re-approves 18 -> OK)
		leader2, err := rt.Bind(ctx, 72, 17, 1, false)
		require.NoError(t, err)
		require.Equal(t, int64(2), leader2.Token().Epoch)

		raw, err = leader2.Execute(ctx, SeqApprove, approvePayload(18))
		require.NoError(t, err)
		rep = decodeReplyForTest(t, raw)
		require.Equal(t, int64(4), rep.snapshotV)
		require.Equal(t, []Participant{{UID: 17, SID: 1}, {UID: 18, SID: 2}}, rep.members)
		require.Equal(t, []Participant{{UID: 19, SID: 3}}, rep.applicants)

		raw, err = leader2.Execute(ctx, SeqApprove, approvePayload(19))
		require.NoError(t, err)
		require.Equal(t, []byte{1, CodeFull}, raw)

		raw, err = leader2.Execute(ctx, SeqApprove, approvePayload(18))
		require.NoError(t, err)
		require.Equal(t, int64(4), decodeReplyForTest(t, raw).snapshotV)

		leader2.Close()
		time.Sleep(idleDelay)
		synctest.Wait()
		_, saves, releases, relVersions = store.stats()
		require.Equal(t, 4, saves)
		require.Equal(t, 2, releases)
		require.Equal(t, []int64{3, 4}, relVersions)

		// Phase 3: cold restore verifies persisted v4 and role visibility
		leader3, err := rt.Bind(ctx, 72, 17, 1, false)
		require.NoError(t, err)
		member3, err := rt.Bind(ctx, 72, 18, 2, false)
		require.NoError(t, err)
		app3, err := rt.Bind(ctx, 72, 19, 3, false)
		require.NoError(t, err)

		raw, err = member3.Execute(ctx, SeqDetail, []byte{1})
		require.NoError(t, err)
		mRep := decodeReplyForTest(t, raw)
		require.Equal(t, int64(4), mRep.snapshotV)
		require.Equal(t, RoleMember, mRep.role)
		require.Equal(t, []Participant{{UID: 17, SID: 1}, {UID: 18, SID: 2}}, mRep.members)
		require.Empty(t, mRep.applicants)

		raw, err = app3.Execute(ctx, SeqDetail, []byte{1})
		require.NoError(t, err)
		aRep := decodeReplyForTest(t, raw)
		require.Equal(t, RoleApplicant, aRep.role)
		require.Empty(t, aRep.members)
		require.Empty(t, aRep.applicants)

		app3.Close()
		member3.Close()
		leader3.Close()
		time.Sleep(idleDelay)
		synctest.Wait()
		acquires, saves, releases, relVersions = store.stats()
		require.Equal(t, 3, acquires)
		require.Equal(t, 4, saves)
		require.Equal(t, 3, releases)
		require.Equal(t, []int64{3, 4, 4}, relVersions)

		require.NoError(t, rt.DrainResult())
	})
}

func TestLastSeatConcurrentRace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newFakeNode("boot-race")
	store := newMemoryStore(node)
	rt := New(store, node)
	defer func() { require.NoError(t, rt.DrainResult()) }()

	// Create guild and submit two applicants (UID 18 and UID 19)
	l1, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	defer l1.Close()
	missingBind, err := rt.Bind(ctx, 72, 17, 1, false)
	require.ErrorIs(t, err, ownership.ErrMissing) // v0 still uncommitted
	require.Nil(t, missingBind)

	_, err = l1.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)
	l2, err := rt.Bind(ctx, 72, 17, 1, false)
	require.NoError(t, err)
	defer l2.Close()

	b18, err := rt.Bind(ctx, 72, 18, 2, false)
	require.NoError(t, err)
	defer b18.Close()
	b19, err := rt.Bind(ctx, 72, 19, 3, false)
	require.NoError(t, err)
	defer b19.Close()

	_, err = b18.Execute(ctx, SeqApply, []byte{1})
	require.NoError(t, err)
	_, err = b19.Execute(ctx, SeqApply, []byte{1})
	require.NoError(t, err)

	// Two concurrent approvals for the last seat (UID 18 vs UID 19)
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][]byte, 2)
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		results[0], errs[0] = l1.Execute(ctx, SeqApprove, approvePayload(18))
	}()
	go func() {
		defer wg.Done()
		<-start
		results[1], errs[1] = l2.Execute(ctx, SeqApprove, approvePayload(19))
	}()
	close(start)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	r0 := decodeReplyForTest(t, results[0])
	r1 := decodeReplyForTest(t, results[1])

	// Exactly one succeeds with v4 and 2 members; the other gets CodeFull.
	okCount, fullCount := 0, 0
	for _, r := range []decodedReply{r0, r1} {
		switch r.code {
		case CodeOK:
			okCount++
			require.Equal(t, int64(4), r.snapshotV)
			require.Len(t, r.members, MaxMembers)
			require.Len(t, r.applicants, 1)
		case CodeFull:
			fullCount++
		default:
			t.Fatalf("unexpected code %d", r.code)
		}
	}
	require.Equal(t, 1, okCount)
	require.Equal(t, 1, fullCount)
	_, saves, _, _ := store.stats()
	require.Equal(t, 4, saves)
}

func TestV0ReservationDisconnectDoesNotCreateGuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		node := newFakeNode("boot-v0")
		store := newMemoryStore(node)
		rt := New(store, node)

		// Create hello binds v0 then disconnects without sending SeqCreate
		b, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		b.Close()
		time.Sleep(idleDelay)
		synctest.Wait()

		// Cold-reloading v0 via non-create Bind must release it and return ErrMissing
		_, err = rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, ownership.ErrMissing)

		// Another player can still bind create=true and become leader
		b2, err := rt.Bind(ctx, 72, 18, 2, true)
		require.NoError(t, err)
		raw, err := b2.Execute(ctx, SeqCreate, []byte{1})
		require.NoError(t, err)
		rep := decodeReplyForTest(t, raw)
		require.Equal(t, int64(1), rep.snapshotV)
		require.Equal(t, RoleLeader, rep.role)
		require.Equal(t, []Participant{{UID: 18, SID: 2}}, rep.members)
		b2.Close()
		require.NoError(t, rt.DrainResult())
	})
}

func TestFencingAndNodeRetirement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newFakeNode("boot-fence")
	store := newMemoryStore(node)
	rt := New(store, node)

	b, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	_, err = b.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)

	// Inject fencing on next Save -> must fail with ErrFenced, never business OK, and evict cache
	store.mu.Lock()
	store.onSave = func(context.Context, int64, int64, bson.M) error {
		return ownership.ErrFenced
	}
	store.mu.Unlock()

	b18, err := rt.Bind(ctx, 72, 18, 2, false)
	require.NoError(t, err)
	reply, err := b18.Execute(ctx, SeqApply, []byte{1})
	require.ErrorIs(t, err, ownership.ErrFenced)
	require.Nil(t, reply)
	require.False(t, b.Valid())
	require.False(t, b18.Valid())

	// Old bindings reject subsequent calls
	_, err = b.Execute(ctx, SeqDetail, []byte{1})
	require.ErrorIs(t, err, ownership.ErrFenced)
	b.Close()
	b18.Close()

	// Node retirement invalidates active bindings and blocks Bind/Execute
	store.mu.Lock()
	store.onSave = nil
	delete(store.held, 72)
	store.mu.Unlock()
	b3, err := rt.Bind(ctx, 72, 17, 1, false)
	require.NoError(t, err)
	node.Retire()
	require.False(t, b3.Valid())
	_, err = b3.Execute(ctx, SeqDetail, []byte{1})
	require.ErrorIs(t, err, ownership.ErrFenced)
	_, err = rt.Bind(ctx, 73, 17, 1, true)
	require.ErrorIs(t, err, ownership.ErrFenced)
	b3.Close()
	_ = rt.DrainResult()
}

func TestUnknownWritePinsKeyAndPreventsBlindReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newFakeNode("boot-unknown")
	store := newMemoryStore(node)
	rt := New(store, node)

	b, err := rt.Bind(ctx, 72, 17, 1, true)
	require.NoError(t, err)
	_, err = b.Execute(ctx, SeqCreate, []byte{1})
	require.NoError(t, err)

	// Simulate committed write with dropped reply -> ErrUnknown
	store.mu.Lock()
	store.onSave = func(_ context.Context, id int64, version int64, set bson.M) error {
		store.mu.Lock()
		next := maps.Clone(store.docs[id])
		for k, v := range set {
			next[k] = v
		}
		next["version"] = version + 1
		store.docs[id] = next
		store.saves++
		store.mu.Unlock()
		return ownership.ErrUnknown
	}
	store.mu.Unlock()

	b18, err := rt.Bind(ctx, 72, 18, 2, false)
	require.NoError(t, err)
	reply, err := b18.Execute(ctx, SeqApply, []byte{1})
	require.ErrorIs(t, err, ownership.ErrUnknown)
	require.Nil(t, reply)
	require.False(t, b18.Valid())

	// Key stays pinned: re-binding returns ErrUnknown instead of blindly re-acquiring
	_, err = rt.Bind(ctx, 72, 17, 1, false)
	require.ErrorIs(t, err, ownership.ErrUnknown)

	// Drain surfaces ErrUnknown without attempting a blind release
	b.Close()
	b18.Close()
	require.ErrorIs(t, rt.DrainResult(), ownership.ErrUnknown)
	_, _, releases, _ := store.stats()
	require.Equal(t, 0, releases)
}

func TestLateReleaseSerializesRebindAndCancelsStaleTimer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		node := newFakeNode("boot-late")
		store := newMemoryStore(node)
		rt := New(store, node)

		b1, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		_, err = b1.Execute(ctx, SeqCreate, []byte{1})
		require.NoError(t, err)

		// Case 1: Rebind before idleDelay cancels timer; late tick does not release active binding.
		b1.Close()
		time.Sleep(idleDelay - time.Second)
		synctest.Wait()
		b2, err := rt.Bind(ctx, 72, 17, 1, false)
		require.NoError(t, err)
		require.Equal(t, b1.Token(), b2.Token())
		time.Sleep(2 * time.Second)
		synctest.Wait()
		_, _, releases, _ := store.stats()
		require.Equal(t, 0, releases)
		require.True(t, b2.Valid())

		// Case 2: Blocked idle Release serializes incoming Bind (gets epoch 2) and fences stale Execute.
		entered := make(chan struct{})
		unblock := make(chan struct{})
		store.mu.Lock()
		store.onRelease = func(context.Context, int64, ownership.Token, int64) error {
			close(entered)
			<-unblock
			return nil
		}
		store.mu.Unlock()

		b2.Close()
		time.Sleep(idleDelay)
		synctest.Wait()
		<-entered

		var b3 *Binding
		bound := make(chan error, 1)
		go func() {
			var bindErr error
			b3, bindErr = rt.Bind(ctx, 72, 17, 1, false)
			bound <- bindErr
		}()
		synctest.Wait()

		close(unblock)
		require.NoError(t, <-bound)
		require.Equal(t, int64(2), b3.Token().Epoch)
		require.NotEqual(t, b2.Token().ActivationID, b3.Token().ActivationID)

		// Stale Execute on b2 fails with ErrFenced
		_, err = b2.Execute(ctx, SeqDetail, []byte{1})
		require.ErrorIs(t, err, ownership.ErrFenced)

		// Active b3 works cleanly
		raw, err := b3.Execute(ctx, SeqDetail, []byte{1})
		require.NoError(t, err)
		require.Equal(t, int64(1), decodeReplyForTest(t, raw).snapshotV)

		store.mu.Lock()
		store.onRelease = nil
		store.mu.Unlock()
		b3.Close()
		require.NoError(t, rt.DrainResult())
		_, err = rt.Bind(ctx, 72, 17, 1, false)
		require.ErrorIs(t, err, actor.ErrStopped)
	})
}

func TestInvalidArgsAndCorruptSnapshotHandling(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("invalid bind arguments rejected before store call", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-args")
		store := newMemoryStore(node)
		rt := New(store, node)
		defer func() { require.NoError(t, rt.DrainResult()) }()

		for _, tc := range []struct {
			id, uid, sid int64
		}{
			{0, 17, 1},
			{-1, 17, 1},
			{72, 0, 1},
			{72, -1, 1},
			{72, 17, 0},
			{72, 17, -1},
		} {
			_, err := rt.Bind(ctx, tc.id, tc.uid, tc.sid, true)
			require.ErrorIs(t, err, ErrInvalid)
		}
		acquires, _, _, _ := store.stats()
		require.Equal(t, 0, acquires)
	})

	t.Run("corrupt snapshot released and retires node if release fails", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-corrupt")
		store := newMemoryStore(node)
		store.docs[72] = bson.M{
			"_id":     int64(72),
			"version": int64(1),
			"closed":  false,
			"leader":  int64(17),
			"members": []Participant{{UID: 99, SID: 1}}, // leader mismatch
		}
		rt := New(store, node)

		_, err := rt.Bind(ctx, 72, 17, 1, false)
		require.Error(t, err)
		require.True(t, node.Valid(), "clean release keeps node valid")
		_, _, releases, _ := store.stats()
		require.Equal(t, 1, releases)

		store.onRelease = func(context.Context, int64, ownership.Token, int64) error {
			return errors.New("release io failed")
		}
		_, err = rt.Bind(ctx, 72, 17, 1, false)
		require.Error(t, err)
		require.False(t, node.Valid(), "failed release after corrupt acquire must retire node")
	})

	t.Run("v0 non-create release failure is not masked as ErrMissing", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-v0-relfail")
		store := newMemoryStore(node)
		store.docs[72] = bson.M{
			"_id":     int64(72),
			"version": int64(0),
			"closed":  false,
		}
		wantErr := errors.New("release v0 failed")
		store.onRelease = func(context.Context, int64, ownership.Token, int64) error {
			return wantErr
		}
		rt := New(store, node)

		_, err := rt.Bind(ctx, 72, 18, 2, false)
		require.ErrorIs(t, err, wantErr)
		require.NotErrorIs(t, err, ownership.ErrMissing)
		require.False(t, node.Valid())
	})

	t.Run("invalid request payload returns CodeInvalid without write", func(t *testing.T) {
		t.Parallel()
		node := newFakeNode("boot-badreq")
		store := newMemoryStore(node)
		rt := New(store, node)
		defer func() { require.NoError(t, rt.DrainResult()) }()

		b, err := rt.Bind(ctx, 72, 17, 1, true)
		require.NoError(t, err)
		defer b.Close()

		raw, err := b.Execute(ctx, SeqCreate, []byte{2})
		require.NoError(t, err)
		require.Equal(t, []byte{1, CodeInvalid}, raw)
		_, saves, _, _ := store.stats()
		require.Equal(t, 0, saves)
	})

	t.Run("ownership Store satisfies Store interface", func(t *testing.T) {
		t.Parallel()
		var _ Store = (*ownership.Store)(nil)
		node := newFakeNode("boot-iface")
		require.NotNil(t, New(newMemoryStore(node), node))
	})
}
