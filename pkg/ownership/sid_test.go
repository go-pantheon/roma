package ownership

import (
	"math"
	"strconv"
	"testing"

	kratosmd "github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestParseIncomingSID(t *testing.T) {
	t.Parallel()

	t.Run("valid_values", func(t *testing.T) {
		t.Parallel()
		for _, want := range []int64{1, 7, math.MaxInt64} {
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxSID, strconv.FormatInt(want, 10)))
			got, err := ParseIncomingSID(ctx)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	})

	t.Run("missing_metadata", func(t *testing.T) {
		t.Parallel()
		_, err := ParseIncomingSID(t.Context())
		require.ErrorIs(t, err, ErrInvalidSID)
	})

	for name, vals := range map[string][]string{
		"absent":          nil,
		"empty":           {""},
		"zero":            {"0"},
		"negative":        {"-1"},
		"plus_sign":       {"+7"},
		"leading_zero":    {"07"},
		"whitespace":      {" 7"},
		"non_numeric":     {"abc"},
		"overflow":        {"9223372036854775808"},
		"duplicate_same":  {"7", "7"},
		"duplicate_other": {"7", "1"},
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			t.Parallel()
			md := metadata.MD{}
			if vals != nil {
				md[xcontext.CtxSID] = vals
			}
			ctx := metadata.NewIncomingContext(t.Context(), md)
			_, err := ParseIncomingSID(ctx)
			require.ErrorIs(t, err, ErrInvalidSID)
		})
	}
}

func TestParseContextSID(t *testing.T) {
	t.Parallel()

	t.Run("kratos_server_context_only", func(t *testing.T) {
		t.Parallel()
		ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxSID, "7")
		got, err := ParseContextSID(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(7), got)
	})

	t.Run("transferred_from_grpc", func(t *testing.T) {
		t.Parallel()
		raw := metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxSID, "7"))
		ctx := xcontext.TransferToServerContext(raw)
		got, err := ParseContextSID(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(7), got)
	})

	t.Run("duplicate_in_grpc_still_rejected_after_transfer", func(t *testing.T) {
		t.Parallel()
		raw := metadata.NewIncomingContext(t.Context(), metadata.MD{xcontext.CtxSID: {"7", "1"}})
		ctx := xcontext.TransferToServerContext(raw)
		_, err := ParseContextSID(ctx)
		require.ErrorIs(t, err, ErrInvalidSID)
	})

	t.Run("duplicate_in_kratos_server_context_rejected", func(t *testing.T) {
		t.Parallel()
		ctx := kratosmd.NewServerContext(t.Context(), kratosmd.New(map[string][]string{xcontext.CtxSID: {"7", "7"}}))
		_, err := ParseContextSID(ctx)
		require.ErrorIs(t, err, ErrInvalidSID)
	})

	t.Run("mismatch_between_grpc_and_server_context_rejected", func(t *testing.T) {
		t.Parallel()
		raw := metadata.NewIncomingContext(t.Context(), metadata.Pairs(xcontext.CtxSID, "7"))
		ctx := xcontext.AppendToServerContext(raw, xcontext.CtxSID, "1")
		_, err := ParseContextSID(ctx)
		require.ErrorIs(t, err, ErrInvalidSID)
	})

	t.Run("missing_both_rejected", func(t *testing.T) {
		t.Parallel()
		_, err := ParseContextSID(t.Context())
		require.ErrorIs(t, err, ErrInvalidSID)
	})
}
