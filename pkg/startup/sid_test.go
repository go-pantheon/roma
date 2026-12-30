package startup

import (
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveServerID(t *testing.T) {
	t.Parallel()

	t.Run("unset defaults to 1", func(t *testing.T) {
		t.Parallel()
		sid, err := ResolveServerID(func(string) (string, bool) { return "", false })
		require.NoError(t, err)
		require.Equal(t, ServerID(1), sid)
		require.True(t, sid.Valid())
		require.Equal(t, int64(1), sid.Int64())
		require.Equal(t, "1", sid.String())
	})

	for _, tc := range []struct {
		name string
		raw  string
		want ServerID
	}{
		{"explicit_1", "1", 1},
		{"explicit_7", "7", 7},
		{"max_int64", strconv.FormatInt(math.MaxInt64, 10), ServerID(math.MaxInt64)},
	} {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			sid, err := ResolveServerID(func(k string) (string, bool) {
				require.Equal(t, EnvServerID, k)
				return tc.raw, true
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, sid)
		})
	}

	for name, raw := range map[string]string{
		"empty":          "",
		"zero":           "0",
		"negative":       "-1",
		"plus_sign":      "+1",
		"leading_zero":   "01",
		"leading_zero_7": "07",
		"leading_space":  " 1",
		"trailing_space": "1 ",
		"trailing_nl":    "1\n",
		"non_numeric":    "abc",
		"overflow_int64": "9223372036854775808",
		"unicode_digits": "１",
		"hex_literal":    "0x1",
	} {
		t.Run("invalid_"+name, func(t *testing.T) {
			t.Parallel()
			sid, err := ResolveServerID(func(string) (string, bool) { return raw, true })
			require.ErrorIs(t, err, ErrInvalidServerID)
			require.Zero(t, sid)
		})
	}
}

//nolint:paralleltest // mutates process env.
func TestServerIDFromEnv(t *testing.T) {
	t.Setenv(EnvServerID, "7")
	sid, err := ServerIDFromEnv()
	require.NoError(t, err)
	require.Equal(t, ServerID(7), sid)

	t.Setenv(EnvServerID, "07")
	_, err = ServerIDFromEnv()
	require.ErrorIs(t, err, ErrInvalidServerID)
}
