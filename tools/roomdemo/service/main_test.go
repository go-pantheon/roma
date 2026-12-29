package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInputsBeforeLogin(t *testing.T) {
	t.Parallel()
	owner := identity{"owner17", "test only"}
	guest := identity{"guest82", "test only"}
	require.NoError(t, checkIdentities(owner, guest))
	for _, bad := range []identity{owner, {}, {"guest82", ""}, {" guest82", "test only"}, {"guest82", "test only "}} {
		err := checkIdentities(owner, bad)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "test only")
	}
}

func TestServiceModes(t *testing.T) {
	t.Parallel()
	path, inspect, ok := parseArgs([]string{"service.json"})
	require.True(t, ok)
	require.False(t, inspect)
	require.Equal(t, "service.json", path)
	path, inspect, ok = parseArgs([]string{"--inspect", "service.json"})
	require.True(t, ok && inspect)
	require.Equal(t, "service.json", path)
	for _, args := range [][]string{nil, {""}, {"--inspect"}, {"--inspect", " "}, {"--inspect", "--inspect"},
		{"--inspect", "cfg", "cfg"}, {"--service", "cfg"}, {"cfg", "--inspect"}, {"--inspect=cfg"}, {"-i"}} {
		_, _, valid := parseArgs(args)
		require.False(t, valid, "%q", args)
	}
}
