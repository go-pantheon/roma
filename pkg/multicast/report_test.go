package multicast

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestReport(t *testing.T) {
	t.Parallel()
	failed := errors.New("partial")
	for _, tc := range []struct {
		r   Report
		err error
	}{
		{Report{Missing: 1, Confirmed: 3}, nil},
		{Report{Missing: 1, Confirmed: 1, Rejected: 1, Unknown: 1}, failed},
		{Report{Missing: 5}, failed},
	} {
		got, err := Parse(tc.r.Trailer(), 5, tc.err)
		require.ErrorIs(t, err, tc.err)
		require.Equal(t, tc.r, got)
	}
	for _, md := range []metadata.MD{nil, metadata.Pairs(key, "1,2,0,0", key, "1,2,0,0"), metadata.Pairs(key, "-1,1,0,0"), metadata.Pairs(key, "0,1,0,0,x"), metadata.Pairs(key, "0,0,0,0"), metadata.Pairs(key, "5,1,0,0"), metadata.Pairs(key, "0,999999999999999999999,0,0"), metadata.Pairs(key, "0,0,0,1")} {
		got, err := Parse(md, 5, nil)
		require.ErrorIs(t, err, ErrUnavailable)
		require.Zero(t, got)
	}
	_, err := Parse(nil, 5, failed)
	require.ErrorIs(t, err, failed)
	require.ErrorIs(t, err, ErrUnavailable)
}
