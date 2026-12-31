//go:build integration

package timers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func startLocalPostgres(t *testing.T) (*pg.DB, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pantheon-timers-pg-")
	require.NoError(t, err)
	started := false
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if started {
			stop := exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-w", "-m", "fast", "stop")
			stop.Dir = dir
			_ = stop.Run()
		}
		_ = os.RemoveAll(dir)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	initCmd := exec.CommandContext(ctx, "initdb", "-D", ".", "-U", "fixture", "--no-sync", "--auth-local=trust", "--auth-host=reject", "--locale=C", "--encoding=UTF8")
	initCmd.Dir = dir
	out, err := initCmd.CombinedOutput()
	require.NoError(t, err, string(out))
	startCmd := exec.CommandContext(ctx, "pg_ctl", "-D", ".", "-l", "test.log", "-w", "-o", "-F -c listen_addresses= -c unix_socket_directories=. -p 5432", "start")
	startCmd.Dir = dir
	started = true
	out, err = startCmd.CombinedOutput()
	require.NoError(t, err, string(out))

	adminDSN := fmt.Sprintf("host='%s' port=5432 user=fixture dbname=postgres sslmode=disable", dir)
	adminPool, cleanup, err := pg.NewPool(pg.NewConfig(adminDSN, "postgres"))
	require.NoError(t, err)
	t.Cleanup(cleanup)

	adminDB := pg.NewDB(adminPool)
	for _, stmt := range []string{
		`CREATE ROLE pantheon LOGIN`,
		`CREATE ROLE timers_bad LOGIN`,
		Schema,
		`GRANT USAGE ON SCHEMA public TO pantheon, timers_bad`,
		`GRANT SELECT, INSERT, UPDATE ON public.player_timers TO pantheon`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON public.player_timers TO timers_bad`,
	} {
		_, err := adminDB.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	return adminDB, filepath.Clean(dir)
}

func TestPostgresTimersLifecycleAndSkipLocked(t *testing.T) {
	_, dir := startLocalPostgres(t)
	ctx := t.Context()

	badDSN := fmt.Sprintf("host='%s' port=5432 user=timers_bad dbname=postgres sslmode=disable", dir)
	badPool, badCleanup, err := pg.NewPool(pg.NewConfig(badDSN, "postgres"))
	require.NoError(t, err)
	defer badCleanup()
	_, err = Open(ctx, pg.NewDB(badPool), "dev/blue/pantheon", 1)
	require.Error(t, err)

	rtDSN := fmt.Sprintf("host='%s' port=5432 user=pantheon dbname=postgres sslmode=disable", dir)
	rtPool, rtCleanup, err := pg.NewPool(pg.NewConfig(rtDSN, "postgres"))
	require.NoError(t, err)
	defer rtCleanup()
	store, err := Open(ctx, pg.NewDB(rtPool), "dev/blue/pantheon", 1)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	for i := range 4 {
		key := Key{Scope: store.Scope(), SID: 1, UID: int64(10 + i), Kind: "k", TaskKey: fmt.Sprintf("t%d", i)}
		got, created, err := store.Schedule(ctx, Task{Key: key, DueAt: now.Add(-time.Second), Payload: json.RawMessage(`{"a":1}`)})
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, StatePending, got.State)
		// Idempotent repeat.
		_, created2, err := store.Schedule(ctx, Task{Key: key, DueAt: now.Add(-time.Second), Payload: json.RawMessage(`{"a":1}`)})
		require.NoError(t, err)
		require.False(t, created2)
		// Conflicting payload.
		_, _, err = store.Schedule(ctx, Task{Key: key, DueAt: now.Add(-time.Second), Payload: json.RawMessage(`{"a":2}`)})
		require.ErrorIs(t, err, ErrConflict)
	}

	// Claim non-overlapping pages via FOR UPDATE SKIP LOCKED.
	page1, err := store.ClaimDueBatch(ctx, now, 30*time.Second, 2)
	require.NoError(t, err)
	require.Len(t, page1, 2)
	page2, err := store.ClaimDueBatch(ctx, now, 30*time.Second, 2)
	require.NoError(t, err)
	require.Len(t, page2, 2)
	page3, err := store.ClaimDueBatch(ctx, now, 30*time.Second, 2)
	require.NoError(t, err)
	require.Empty(t, page3)

	// RecordEpoch + Complete + stale epoch rejection.
	t0 := page1[0]
	_, err = store.RecordEpoch(ctx, t0.Key, t0.Version, 2, now)
	require.NoError(t, err)
	_, err = store.RecordEpoch(ctx, t0.Key, t0.Version, 1, now)
	require.ErrorIs(t, err, ownership.ErrFenced)
	require.ErrorIs(t, store.Complete(ctx, t0.Key, t0.Version, 1, now), ownership.ErrFenced)
	require.NoError(t, store.Complete(ctx, t0.Key, t0.Version, 2, now))

	// Cancel soft-state on page1[1].
	t1 := page1[1]
	cancelled, err := store.Cancel(ctx, t1.UID, t1.Kind, t1.TaskKey, t1.Version, 2, now)
	require.NoError(t, err)
	require.Equal(t, StateCancelled, cancelled.State)
	// Stale epoch cancel and reschedule rejected with ErrFenced.
	_, err = store.Cancel(ctx, t0.UID, t0.Kind, t0.TaskKey, t0.Version, 1, now)
	require.ErrorIs(t, err, ownership.ErrFenced)
	require.ErrorIs(t, store.Reschedule(ctx, t0.Key, t0.Version, 1, now.Add(time.Minute), now), ownership.ErrFenced)
	// Cannot cancel done task.
	_, err = store.Cancel(ctx, t0.UID, t0.Kind, t0.TaskKey, t0.Version, 2, now)
	require.ErrorIs(t, err, ErrConflict)
	// Verify soft-state row still exists (no DELETE).
	stillThere, err := store.Get(ctx, t1.UID, t1.Kind, t1.TaskKey)
	require.NoError(t, err)
	require.Equal(t, StateCancelled, stillThere.State)
}
