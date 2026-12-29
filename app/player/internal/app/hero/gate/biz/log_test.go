package biz

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/app/internal/logtest"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const heroCtxMarker = "CTX_IDENTITY_HERO_MARKER"

type heroLogTestContext struct {
	life.Context
	player *userobj.User
}

func newHeroLogTestContext(t *testing.T, uid int64) *heroLogTestContext {
	t.Helper()
	base := logtest.WithIdentityMarker(t.Context(), heroCtxMarker)
	return &heroLogTestContext{
		Context: life.NewContext(base, new(life.Worker), nil),
		player:  userobj.NewUser(uid),
	}
}

func (c *heroLogTestContext) User() *userobj.User                                   { return c.player }
func (c *heroLogTestContext) UID() int64                                            { return c.player.ID }
func (c *heroLogTestContext) EmitEvent(life.WorkerEventType, ...life.WithArg) error { return nil }
func (c *heroLogTestContext) Push(int32, int32, int64, proto.Message) error         { return nil }

func TestHeroUpgradeRecoverFailureLogRedacted(t *testing.T) {
	t.Parallel()
	loadHeroCatalog()

	const testUID int64 = 991703
	capture := logtest.NewCapture()
	logger := capture.Logger()
	uc := &HeroUseCase{
		log:       logger.With("module", "player/hero/gate/biz"),
		heroDo:    domain.NewHeroDomain(logger),
		storageDo: storagedo.NewStorageDomain(logger),
	}

	ctx := newHeroLogTestContext(t, testUID)
	hero, err := object.NewHero(testHeroID)
	require.NoError(t, err)
	ctx.player.HeroList().Heroes[testHeroID] = hero
	ctx.player.Storage().RecoveryInfos[3] = nil

	sc, err := uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
	require.NoError(t, err)
	require.Equal(t, climsg.SCHeroLevelUpgrade_ErrUnspecified, sc.Code)
	require.Equal(t, int64(1), hero.Level)
	dirty, immediate := ctx.Changes()
	require.False(t, dirty)
	require.False(t, immediate)

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "recover before hero upgrade failed", "player/hero/gate/biz", sli.ErrorOther)
	logtest.AssertNoForbidden(t, raw,
		"991703",
		heroCtxMarker,
		"RecoveryInfo",
		"game data not found",
		"goroutine ",
		"storage.go:",
		`"uid"`,
		`"error"`,
	)
}

//nolint:paralleltest // Temporarily mutates shared catalog HeroBase ID to trigger real unlock failure.
func TestHeroUnlockFailureLogRedacted(t *testing.T) {
	loadHeroCatalog()

	const testUID int64 = 991713
	capture := logtest.NewCapture()
	logger := capture.Logger()
	uc := &HeroUseCase{
		log:       logger.With("module", "player/hero/gate/biz"),
		heroDo:    domain.NewHeroDomain(logger),
		storageDo: storagedo.NewStorageDomain(logger),
	}

	ctx := newHeroLogTestContext(t, testUID)
	hero1, err := object.NewHero(testHeroID)
	require.NoError(t, err)
	ctx.player.HeroList().Heroes[testHeroID] = hero1

	piece := gamedata.GetResourceItemData(testHero2PieceID)
	require.NotNil(t, piece)
	ctx.player.Storage().Items[testHero2PieceID] = storageobj.NewItemInfo(piece, 10)

	hero2 := gamedata.GetHeroBaseData(testHero2ID)
	require.NotNil(t, hero2)
	origID := hero2.ID
	hero2.ID = 998877
	defer func() { hero2.ID = origID }()

	post := uc.onItemsAdded(ctx, []int64{testHero2PieceID})
	require.Nil(t, post)
	require.Equal(t, uint64(10), ctx.player.Storage().Items[testHero2PieceID].Amount())
	dirty, immediate := ctx.Changes()
	require.False(t, dirty)
	require.False(t, immediate)

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "unlock hero failed", "player/hero/gate/biz", sli.ErrorOther)
	logtest.AssertNoForbidden(t, raw,
		"991713",
		"998877",
		heroCtxMarker,
		"game data not found",
		"goroutine ",
		"hero.go:",
		`"hero"`,
		`"uid"`,
		`"error"`,
	)
}
