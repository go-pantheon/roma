package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdmin(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	var out bytes.Buffer
	require.NoError(t, runAdmin(t.Context(), &out))
	require.Contains(t, out.String(), "配置中有 5 种道具")
	require.Contains(t, out.String(), "余额仍为 1。\nADMIN OK\n")
}
