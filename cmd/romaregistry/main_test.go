package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func TestRunRejectsArguments(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run([]string{"--extra"}, &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "usage: roma-registry")
}

func TestRunFailsOnStdoutError(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	code := run(nil, failWriter{}, &stderr)
	require.Equal(t, 1, code)
	require.Contains(t, stderr.String(), "write stdout failed")
}

func TestRunEndToEnd(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run(nil, &stdout, &stderr)
	require.Equal(t, 0, code, "stderr=%s", stderr.String())
	require.Empty(t, stderr.String())
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	require.NotEmpty(t, lines)
	require.Equal(t, "ROMA_REGISTRY_OK", lines[len(lines)-1])
}
