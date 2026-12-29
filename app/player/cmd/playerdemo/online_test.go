package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOnlineDemo(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	var out bytes.Buffer
	require.NoError(t, runOnlineDemo(t.Context(), &out))
	require.Contains(t, out.String(), "当天 3 秒，累计 204 秒")
}
