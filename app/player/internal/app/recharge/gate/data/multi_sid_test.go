package data

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestOrderPgRepoRejectedInMultiSIDMode(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "0")
	repo, err := NewOrderPgRepo(nil, slog.Default())
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	require.Nil(t, repo)

	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)

		// Construction succeeds so multi-SID player startup does not fail,
		// while every read/write is explicitly rejected before touching PG.
		repo, err = NewOrderPgRepo(nil, slog.Default())
		require.NoError(t, err)
		require.ErrorIs(t, repo.InsertIfAbsent(t.Context(), domain.Order{}), startup.ErrMultiSIDForbidden)
		_, err = repo.Get(t.Context(), pkg.StoreApple, "tx-1")
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)

		openRepo := OpenOrders(nil)
		require.ErrorIs(t, openRepo.InsertIfAbsent(t.Context(), domain.Order{}), startup.ErrMultiSIDForbidden)
		_, err = openRepo.Get(t.Context(), pkg.StoreGoogle, "tx-2")
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
	}
}
