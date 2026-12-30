package data

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestAdminOrderPgRepoRejectedInMultiSIDMode(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "0")
	repo, err := NewOrderPgRepo(nil, slog.Default())
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	require.Nil(t, repo)

	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)
		repo, err = NewOrderPgRepo(nil, slog.Default())
		require.NoError(t, err)

		_, err = repo.GetByID(t.Context(), pkg.StoreApple, "tx-1")
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
		_, _, err = repo.GetList(t.Context(), 0, 10, &dbv1.OrderProto{})
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
		err = repo.UpdateAckStateByID(t.Context(), pkg.StoreApple, "tx-1", dbv1.OrderAckState_ORDER_ACK_STATE_GM_SUCCEEDED)
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
	}
}
