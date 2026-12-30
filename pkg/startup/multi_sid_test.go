package startup

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveMultiSID(t *testing.T) {
	t.Parallel()

	enabled, err := ResolveMultiSID(func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	require.False(t, enabled)

	enabled, err = ResolveMultiSID(func(k string) (string, bool) {
		require.Equal(t, EnvMultiSID, k)
		return "1", true
	})
	require.NoError(t, err)
	require.True(t, enabled)

	for _, bad := range []string{"", "0", "2", "true", "false", " 1", "1 ", "+1", "01", "yes"} {
		t.Run("reject_"+bad, func(t *testing.T) {
			t.Parallel()
			enabled, err := ResolveMultiSID(func(string) (string, bool) { return bad, true })
			require.ErrorIs(t, err, ErrInvalidMultiSID)
			require.False(t, enabled)
		})
	}
}

func TestResolveStorageTarget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		env           map[string]string
		want          StorageTarget
		wantSecondary bool
		wantErr       error
	}{
		{
			name: "single_default",
			env:  map[string]string{},
			want: StorageTarget{
				MultiSID:    false,
				SID:         1,
				Database:    "pantheon",
				RuntimeUser: "pantheon",
				InitUser:    "pantheon_init",
			},
		},
		{
			name: "single_explicit_sid7_preserves_legacy_contract",
			env:  map[string]string{EnvServerID: "7"},
			want: StorageTarget{
				MultiSID:    false,
				SID:         7,
				Database:    "pantheon",
				RuntimeUser: "pantheon",
				InitUser:    "pantheon_init",
			},
		},
		{
			name: "multi_default_sid1_uses_pantheon",
			env:  map[string]string{EnvMultiSID: "1"},
			want: StorageTarget{
				MultiSID:    true,
				SID:         1,
				Database:    "pantheon",
				RuntimeUser: "pantheon",
				InitUser:    "pantheon_init",
			},
		},
		{
			name: "multi_explicit_sid1_uses_pantheon",
			env:  map[string]string{EnvMultiSID: "1", EnvServerID: "1"},
			want: StorageTarget{
				MultiSID:    true,
				SID:         1,
				Database:    "pantheon",
				RuntimeUser: "pantheon",
				InitUser:    "pantheon_init",
			},
		},
		{
			name: "multi_sid7_uses_isolated_db_and_roles",
			env:  map[string]string{EnvMultiSID: "1", EnvServerID: "7"},
			want: StorageTarget{
				MultiSID:    true,
				SID:         7,
				Database:    "pantheon_s7",
				RuntimeUser: "pantheon_s7",
				InitUser:    "pantheon_s7_init",
			},
			wantSecondary: true,
		},
		{
			name:    "invalid_multi_zero",
			env:     map[string]string{EnvMultiSID: "0"},
			wantErr: ErrInvalidMultiSID,
		},
		{
			name:    "invalid_sid_with_multi",
			env:     map[string]string{EnvMultiSID: "1", EnvServerID: "07"},
			wantErr: ErrInvalidServerID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveStorageTarget(func(k string) (string, bool) {
				v, ok := tc.env[k]
				return v, ok
			})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantSecondary, got.IsSecondary())
		})
	}
}

func TestExpectedMongoHelpersRejectInvalidSID(t *testing.T) {
	t.Parallel()

	for _, sid := range []ServerID{0, -1, -7} {
		_, err := ExpectedMongoDatabase(sid, false)
		require.ErrorIs(t, err, ErrInvalidServerID)
		_, err = ExpectedMongoDatabase(sid, true)
		require.ErrorIs(t, err, ErrInvalidServerID)
		_, err = ExpectedMongoRuntimeUser(sid, true)
		require.ErrorIs(t, err, ErrInvalidServerID)
		_, err = ExpectedMongoInitUser(sid, true)
		require.ErrorIs(t, err, ErrInvalidServerID)
	}
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestMultiSIDEnabledFromEnv(t *testing.T) {
	t.Setenv(EnvMultiSID, "1")
	enabled, err := MultiSIDEnabled()
	require.NoError(t, err)
	require.True(t, enabled)
	require.ErrorIs(t, RejectMultiSID(), ErrMultiSIDForbidden)

	t.Setenv(EnvMultiSID, "0")
	enabled, err = MultiSIDEnabled()
	require.ErrorIs(t, err, ErrInvalidMultiSID)
	require.False(t, enabled)
	require.ErrorIs(t, RejectMultiSID(), ErrInvalidMultiSID)

	t.Setenv(EnvMultiSID, "1")
	t.Setenv(EnvServerID, "7")
	target, err := StorageTargetFromEnv()
	require.NoError(t, err)
	require.Equal(t, "pantheon_s7", target.Database)
	require.Equal(t, "pantheon_s7", target.RuntimeUser)
	require.Equal(t, "pantheon_s7_init", target.InitUser)
	require.True(t, target.IsSecondary())
}
