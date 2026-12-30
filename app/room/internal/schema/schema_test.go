package schema

import (
	"testing"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

func TestRejectInvalidTarget(t *testing.T) {
	t.Parallel()
	require.Error(t, Verify(t.Context(), nil))
	cfg := &conf.Data{Mongo: &conf.Data_Mongo{
		Source:   "pantheon_init:example@mongo-0/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
		Database: "pantheon",
	}}
	err := Verify(t.Context(), cfg)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "example")
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestMultiSIDVerifyTargets(t *testing.T) {
	t.Setenv("PANTHEON_USER_UUID", "00112233445566778899aabbccddeeff")
	t.Setenv("PANTHEON_SPACES_UUID", "98000000000000000000000000000002")

	t.Setenv(startup.EnvMultiSID, "0")
	require.ErrorIs(t, Verify(t.Context(), nil), startup.ErrInvalidMultiSID)

	// Single-server mode with explicit SID=7 still requires pantheon DB and rejects pantheon_s7.
	t.Setenv(startup.EnvServerID, "7")
	targetSingle7, err := startup.ResolveStorageTarget(func(k string) (string, bool) {
		if k == startup.EnvServerID {
			return "7", true
		}
		return "", false
	})
	require.NoError(t, err)
	s7Cfg := &conf.Data{Mongo: &conf.Data_Mongo{
		Source:   "pantheon_s7:room-secret-7@mongo-0/pantheon_s7?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
		Database: "pantheon_s7",
	}}
	err = VerifyForTarget(t.Context(), s7Cfg, targetSingle7)
	require.ErrorContains(t, err, "MongoDB schema target")
	require.NotContains(t, err.Error(), "room-secret-7")

	// Multi-SID SID=7 rejects pantheon DB and pantheon user.
	t.Setenv(startup.EnvMultiSID, "1")
	t.Setenv(startup.EnvServerID, "7")
	s1Cfg := &conf.Data{Mongo: &conf.Data_Mongo{
		Source:   "pantheon:room-secret-1@mongo-0/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
		Database: "pantheon",
	}}
	err = Verify(t.Context(), s1Cfg)
	require.ErrorContains(t, err, "MongoDB schema target")
	require.NotContains(t, err.Error(), "room-secret-1")
}
