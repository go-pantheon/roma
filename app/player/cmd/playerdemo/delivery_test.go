package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/stretchr/testify/require"
)

const deliveryEntryEnv = "ROMA_TEST_DELIVERY_ENTRY"

func TestDeliveryCLI(t *testing.T) {
	t.Parallel()
	if os.Getenv(deliveryEntryEnv) == "1" {
		os.Args = append([]string{"roma-player"}, strings.Fields(os.Getenv("ROMA_TEST_DELIVERY_ARGS"))...)
		main()
		os.Exit(0)
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(dir, "roma-player")
	require.NoError(t, os.Link(exe, bin))

	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()

	invoke := func(args string) (string, string, error) {
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestDeliveryCLI$") //nolint:gosec // re-exec current test binary
		cmd.Env = append(os.Environ(), deliveryEntryEnv+"=1", "ROMA_TEST_DELIVERY_ARGS="+args)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		return stdout.String(), stderr.String(), runErr
	}

	// Missing catalog must fail cleanly without panic or DELIVERY_OK.
	stdout, stderr, err := invoke("--delivery")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "catalog")
	require.NotContains(t, stderr, "panic:")
	require.NotContains(t, stdout, "DELIVERY_OK")

	// Install catalog beside binary and run full --delivery mode.
	catalogDir := filepath.Join(dir, "catalog")
	require.NoError(t, os.CopyFS(catalogDir, os.DirFS(sourceCatalog)))
	stdout, stderr, err = invoke("--delivery")
	require.NoError(t, err, stderr)
	require.NotContains(t, stderr, "panic:")
	require.NotContains(t, stdout, "\r")
	require.True(t, strings.HasSuffix(stdout, "\n"))
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	require.Equal(t, 1, countLines(lines, "DELIVERY_DIAG_OK"))
	require.Equal(t, 1, countLines(lines, "DELIVERY_OK"))
	require.Equal(t, "DELIVERY_DIAG_OK", lines[len(lines)-2])
	require.Equal(t, "DELIVERY_OK", lines[len(lines)-1])

	// Reject extra or mixed arguments with empty stdout and sanitized stderr.
	for _, badArgs := range []string{
		"--delivery --unexpected",
		"--delivery extra",
		"--delivery --admin",
		"--admin --delivery",
	} {
		stdout, stderr, err = invoke(badArgs)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.NotEmpty(t, stderr)
		require.NotContains(t, stderr, "panic:")
		require.NotContains(t, stdout, "DELIVERY_OK")
	}
}

func TestDeliveryRejectsMixedArgs(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--delivery", "--unexpected"},
		{"--delivery", "extra"},
		{"--delivery", "--admin"},
		{"--admin", "--delivery"},
	} {
		var out bytes.Buffer
		require.Error(t, run(t.Context(), args, strings.NewReader(""), &out, io.Discard))
		require.Empty(t, out.String())
	}
}

func TestDeliveryDemoScenarios(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	scope, err := settlement.DeliveryScope(profile.ProfileDev, demoColor, deliveryDemoDatabase)
	require.NoError(t, err)

	t.Run("login_and_online_tick", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryLoginAndOnline(t.Context(), scope, &out))
		require.Contains(t, out.String(), "登录延迟可见")
	})
	t.Run("idle_probe_arrival_and_conflict", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryIdleProbeArrivalAndConflict(t.Context(), scope, &out))
		require.Contains(t, out.String(), "空闲周期轻量探测")
	})
	t.Run("full_inventory_retention_and_recovery", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryFullInventoryRetention(t.Context(), scope, &out))
		require.Contains(t, out.String(), "满仓整单预检保留")
	})
	t.Run("legacy_save_and_corrupt_receipt", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryLegacyAndCorrupt(t.Context(), scope, &out))
		require.Contains(t, out.String(), "旧档向下兼容")
	})
	t.Run("save_unknown_reconcile", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliverySaveUnknown(t.Context(), scope, &out))
		require.Contains(t, out.String(), "Save 未知结果")
	})
	t.Run("ack_unknown_takeover_and_conflict", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryAckUnknownAndTakeover(t.Context(), scope, &out))
		require.Contains(t, out.String(), "Ack 未知重读")
	})
	t.Run("readonly_diagnosis", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		require.NoError(t, deliveryReadOnlyDiagnosis(scope, &out))
		require.Contains(t, out.String(), "DELIVERY_DIAG_OK")
	})
}

func TestMemoryDeliveryStoreSemantics(t *testing.T) {
	t.Parallel()
	scope, err := settlement.DeliveryScope(profile.ProfileDev, demoColor, deliveryDemoDatabase)
	require.NoError(t, err)
	store := newMemoryDeliveryStore(scope)
	order := store.enqueue("tx-sem-1", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 10})

	// Pending order returns (nil, nil) from Get, true from HasPending, and is returned by NextPending.
	hasPending, err := store.HasPending(t.Context(), demoUID)
	require.NoError(t, err)
	require.True(t, hasPending)

	hasOther, err := store.HasPending(t.Context(), demoUID+1)
	require.NoError(t, err)
	require.False(t, hasOther)

	_, err = store.HasPending(t.Context(), 0)
	require.ErrorIs(t, err, settlement.ErrInvalid)

	store.setNextProbeErr(ownership.ErrUnknown)
	_, err = store.HasPending(t.Context(), demoUID)
	require.ErrorIs(t, err, ownership.ErrUnknown)
	// One-shot probe error clears automatically on the next call.
	hasPending, err = store.HasPending(t.Context(), demoUID)
	require.NoError(t, err)
	require.True(t, hasPending)

	proof, err := store.Get(t.Context(), order)
	require.NoError(t, err)
	require.Nil(t, proof)

	next, err := store.NextPending(t.Context(), demoUID)
	require.NoError(t, err)
	require.Equal(t, order, *next)

	// Content mismatch is rejected by Get and Ack.
	tampered := order
	tampered.Cents++
	_, err = store.Get(t.Context(), tampered)
	require.ErrorIs(t, err, settlement.ErrConflict)

	validProof := settlement.DeliveryProof{
		Order:        order,
		Version:      2,
		Epoch:        1,
		BootID:       "boot-a",
		ActivationID: "act-a",
	}
	require.NoError(t, store.Ack(t.Context(), validProof))
	// Identical proof is idempotent.
	require.NoError(t, store.Ack(t.Context(), validProof))
	// Conflicting proof on same order is rejected.
	conflictProof := validProof
	conflictProof.ActivationID = "act-b"
	require.ErrorIs(t, store.Ack(t.Context(), conflictProof), settlement.ErrConflict)

	// After ack, HasPending returns false, NextPending returns nil and Get returns exact proof.
	hasPending, err = store.HasPending(t.Context(), demoUID)
	require.NoError(t, err)
	require.False(t, hasPending)

	next, err = store.NextPending(t.Context(), demoUID)
	require.NoError(t, err)
	require.Nil(t, next)

	gotProof, err := store.Get(t.Context(), order)
	require.NoError(t, err)
	require.Equal(t, validProof, *gotProof)
}

func TestMemoryDeliveryStoreWaitCancellable(t *testing.T) {
	t.Parallel()
	scope, err := settlement.DeliveryScope(profile.ProfileDev, demoColor, deliveryDemoDatabase)
	require.NoError(t, err)
	store := newMemoryDeliveryStore(scope)
	order := store.enqueue("tx-wait-cancel", demoUID, deliveryProductGift, deliveryPriceGift, map[int64]uint64{deliveryPrimaryItemID: 1})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = store.wait(ctx, func() bool { return store.isAcked(order) })
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func countLines(lines []string, target string) int {
	n := 0
	for _, line := range lines {
		if line == target {
			n++
		}
	}
	return n
}
