package main

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDrainDemo(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	require.NoError(t, runDrainDemo(t.Context(), &out))
	text := out.String()
	require.Contains(t, text, "超时仍有 1 人未退出")
	require.Contains(t, text, "排空完成，未决 1 人")
}

func TestDrainDemoCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, runDrainDemo(ctx, io.Discard), context.Canceled)
}
