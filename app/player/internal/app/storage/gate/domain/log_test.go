package domain

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/internal/logtest"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const storageDomainCtxMarker = "CTX_IDENTITY_STORAGE_DOMAIN_MARKER"

type domainLogTestContext struct {
	life.Context
	player *userobj.User
}

func newDomainLogTestContext(t *testing.T, uid int64) *domainLogTestContext {
	t.Helper()
	base := logtest.WithIdentityMarker(t.Context(), storageDomainCtxMarker)
	return &domainLogTestContext{
		Context: life.NewContext(base, new(life.Worker), nil),
		player:  userobj.NewUser(uid),
	}
}

func (c *domainLogTestContext) User() *userobj.User                                   { return c.player }
func (c *domainLogTestContext) UID() int64                                            { return c.player.ID }
func (c *domainLogTestContext) EmitEvent(life.WorkerEventType, ...life.WithArg) error { return nil }
func (c *domainLogTestContext) Push(int32, int32, int64, proto.Message) error         { return nil }

func TestRecoverFailureBeforeAddAndCostLogsRedacted(t *testing.T) {
	t.Parallel()
	loadCatalog()

	const testUID int64 = 991702
	capture := logtest.NewCapture()
	do := NewStorageDomain(capture.Logger())
	ctx := newDomainLogTestContext(t, testUID)
	ctx.player.Storage().RecoveryInfos[3] = nil

	item1 := gamedata.GetResourceItemData(1)
	require.NotNil(t, item1)
	err := do.Add(ctx, WithItems(gamedata.NewItemPrize(item1, 1)))
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)

	costs, err := gamedata.TryNewCosts(map[int64]uint64{1: 1})
	require.NoError(t, err)
	err = do.Cost(ctx, costs)
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)

	dirty, immediate := ctx.Changes()
	require.False(t, dirty)
	require.False(t, immediate)

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 2, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "recover failed before add", "player/storage/gate/domain", sli.ErrorOther)
	logtest.AssertSummary(t, recs[1], raw, slog.LevelError, "recover failed before cost", "player/storage/gate/domain", sli.ErrorOther)
	logtest.AssertNoForbidden(t, raw,
		"991702",
		storageDomainCtxMarker,
		"RecoveryInfo",
		"game data not found",
		"goroutine ",
		"storage.go:",
		`"uid"`,
		`"error"`,
	)
}
