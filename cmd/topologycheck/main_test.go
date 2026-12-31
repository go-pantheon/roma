package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTopologyCheckGenerateAndValidate(t *testing.T) {
	t.Parallel()
	var genOut bytes.Buffer
	err := run([]string{
		"generate",
		"--profile=DEV",
		"--color=local",
		"--sids=1",
		"--gates=2",
		"--guild=true",
		"--guild-v2=true",
		"--payment-delivery=true",
		"--timers=true",
		"--broadcast=discovery",
	}, nil, &genOut)
	require.NoError(t, err)

	var valOut bytes.Buffer
	err = run([]string{"validate", "-"}, bytes.NewReader(genOut.Bytes()), &valOut)
	require.NoError(t, err)
	require.Equal(t, "TOPOLOGY_OK\n", valOut.String())

	mutated := strings.Replace(genOut.String(), `"PANTHEON_GUILD": "1"`, `"PANTHEON_GUILD": "0"`, 1)
	require.Error(t, run([]string{"validate", "-"}, strings.NewReader(mutated), &valOut))
}

func TestTopologyCheckValidateBundle(t *testing.T) {
	t.Parallel()
	bundle := `{"schema":"pantheon.config-bundle/v1","mode":"default","resources":[{"kind":"Secret"},{"kind":"Deployment"},{"kind":"Service"}]}`
	var out bytes.Buffer
	require.NoError(t, run([]string{"validate-bundle", "-"}, strings.NewReader(bundle), &out))
	require.Equal(t, "BUNDLE_GO_OK\n", out.String())
}
