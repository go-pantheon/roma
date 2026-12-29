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
