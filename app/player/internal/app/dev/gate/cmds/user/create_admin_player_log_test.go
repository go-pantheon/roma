package user_test

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/internal/logtest"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

const adminCtxMarker = "CTX_IDENTITY_DEV_ADMIN_MARKER"

//nolint:paralleltest // Swaps slog.Default and temporarily mutates a shared catalog entry.
func TestCreateAdminPlayerFailureLogRedacted(t *testing.T) {
	loadCatalog()

	capture := logtest.NewCapture()
	prevLogger := slog.Default()
	slog.SetDefault(capture.Logger())
	defer slog.SetDefault(prevLogger)

	item3 := gamedata.GetResourceItemData(3)
	require.NotNil(t, item3)
	origID := item3.ID
	item3.ID = -1
	defer func() { item3.ID = origID }()

	ctx := newAdminContext(t)
	ctx.player.ID = 991704
	ctx.Context = life.NewContext(logtest.WithIdentityMarker(t.Context(), adminCtxMarker), new(life.Worker), nil)

	sc := ctx.execute(t)
	require.Equal(t, climsg.SCDevExecute_ErrArgFormat, sc.Code)
	require.NotEmpty(t, sc.Message)
	ctx.requireNoEffects(t)
	require.False(t, ctx.player.DevAdminInitialized)

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "failed to create admin player", "", sli.ErrorOther)
	logtest.AssertNoForbidden(t, raw,
		"991704",
		adminCtxMarker,
		"itemID=3",
		"game data not found",
		"goroutine ",
		`"error"`,
	)
}
