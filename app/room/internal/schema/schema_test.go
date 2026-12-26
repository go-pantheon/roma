package schema

import (
	"testing"

	"github.com/go-pantheon/roma/app/room/internal/conf"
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
