package gate_test

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/space"
	"github.com/stretchr/testify/require"
)

const crashID = total + 1

// Only the private child executes this test. Exit without Stop, lease revoke
// or any cleanup after observing the second checkpoint through the runtime.
func TestCrashWorker(t *testing.T) {
	t.Parallel()
	require.Equal(t, "child", os.Getenv("CANARY_MODE"))
	l := connectLab(t)
	g := startGroup(t, l.start(t, "D2-A-child"), crashID, crashID)
	ctx := t.Context()
	a, err := g.rt.Bind(ctx, crashID, true)
	require.NoError(t, err)
	_, err = g.rt.Execute(ctx, a, space.Command{ID: crashID, Actor: 1101, Kind: 2, Action: space.Create}, 1700000101)
	require.NoError(t, err)
	_, err = g.rt.Execute(ctx, a, space.Command{ID: crashID, Actor: 7001, Action: space.Request}, 1700000102)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		s, e := g.rt.Load(ctx, a)
		return e == nil && s.Version == 2
	}, 5*time.Second, 20*time.Millisecond)
	os.Exit(37)
}

func crashWorker(t *testing.T) {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	self, err := os.Stat(binary)
	require.NoError(t, err)
	worker, err := os.Stat("./canary.test")
	require.NoError(t, err)
	require.True(t, os.SameFile(self, worker))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, "./canary.test", "-test.run=^TestCrashWorker$", "-test.timeout=15s")
	child.Env = append(os.Environ(), "CANARY_MODE=child")
	log, err := child.CombinedOutput()
	var exited *exec.ExitError
	require.ErrorAs(t, err, &exited, "expected abrupt exit: %s", log)
	require.Equal(t, 37, exited.ExitCode(), "unexpected child result: %s", log)
	require.NotContains(t, string(log), "DATA RACE")
}

func (f *fleet) waitExpiry(t *testing.T, old ownership.Token) {
	t.Helper()
	ctx := t.Context()
	start := time.Now()
	alive, err := f.next.Alive(ctx, old.BootID)
	require.NoError(t, err)
	require.True(t, alive, "child lease disappeared before observation")
	token, _, err := f.next.store.Acquire(ctx, crashID, false)
	var owned *ownership.OwnedError
	require.ErrorAs(t, err, &owned)
	require.Equal(t, old.BootID, owned.BootID)
	require.Zero(t, token)
	samples := 0
	for alive {
		require.Less(t, time.Since(start), 25*time.Second)
		require.Equal(t, f.keys[total].last, f.verify(t, total))
		samples++
		time.Sleep(250 * time.Millisecond)
		alive, err = f.next.Alive(ctx, old.BootID)
		require.NoError(t, err)
	}
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 10*time.Second)
	require.Less(t, elapsed, 25*time.Second)
	require.GreaterOrEqual(t, samples, 30)
	t.Logf("child_exit=37 old_boot=%s early_claim_denied=1 lease_expiry_ms=%d neighbor_100_checks=%d", old.BootID, elapsed.Milliseconds(), samples)
}

func (f *fleet) crashAndRecover(t *testing.T) {
	t.Helper()
	crashWorker(t)
	ctx := t.Context()
	before := f.read(t, crashID)
	want := space.New(crashID, 1101, 2, 1700000101)
	want.Version = 2
	want.Requests = []int64{7001}
	require.True(t, validRow(before, want, before.token()))
	require.EqualValues(t, 1, before.Meta.Epoch)
	require.NotEqual(t, f.next.BootID(), before.Meta.Boot)
	require.NotEqual(t, f.old.BootID(), before.Meta.Boot)
	f.waitExpiry(t, before.token())
	require.Equal(t, before, f.read(t, crashID))
	g := startGroup(t, f.next, crashID, crashID)
	a, err := g.rt.Bind(ctx, crashID, false)
	require.NoError(t, err)
	require.EqualValues(t, 2, a.Token().Epoch)
	require.Equal(t, f.next.BootID(), a.Token().BootID)
	require.NotEqual(t, before.Meta.Activation, a.Token().ActivationID)
	s, err := g.rt.Load(ctx, a)
	require.NoError(t, err)
	require.Equal(t, want, s)
	require.ErrorIs(t, ownership.CanaryLateSave(ctx, f.rooms, crashID, before.token(), want.Version), ownership.ErrFenced)
	now := f.read(t, crashID)
	require.True(t, validRow(now, want, a.Token()))
	require.Equal(t, before.Meta.Commit, now.Meta.Commit)
	require.Equal(t, before.Meta.Digest, now.Meta.Digest)

	_, err = g.rt.Execute(ctx, a, space.Command{ID: crashID, Actor: 7002, Action: space.Request}, 1700000103)
	require.NoError(t, err)
	close(g.gate.proceed)
	require.NoError(t, g.rt.Stop(ctx))
	want.Version++
	want.Requests = append(want.Requests, 7002)
	final := f.read(t, crashID)
	require.Equal(t, want, final.State)
	require.Equal(t, ownership.Token{Epoch: 2}, final.token())
	require.NotEqual(t, now.Meta.Commit, final.Meta.Commit)
	require.NotEqual(t, now.Meta.Digest, final.Meta.Digest)
	require.Equal(t, f.keys[total].last, f.verify(t, total))
	t.Log("id=101 epoch=1->2 version=2->2->3 stale_save_rejected=1 requests=[7001,7002] released=1")
}
