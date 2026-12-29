package main

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestIdleReconnect(t *testing.T) {
	t.Parallel()
	initProfile()
	require.NoError(t, loadTestCatalog())
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, runIdleReconnect(t.Context(), &out))
		require.Contains(t, out.String(), "第 2 代")
		require.Contains(t, out.String(), "REACTIVATED 17 2")
	})
}

func TestIdleCanceled(t *testing.T) {
	t.Parallel()
	initProfile()
	require.NoError(t, loadTestCatalog())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	require.ErrorIs(t, runIdleReconnect(ctx, &out), context.Canceled)
	require.NotContains(t, out.String(), "REACTIVATED")
}
