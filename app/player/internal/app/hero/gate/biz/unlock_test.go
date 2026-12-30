package biz

import (
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userdomain "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
)

const (
	testHero2ID      int64 = 2
	testHero2PieceID int64 = 5
	testMissingID    int64 = 999999
)

type recordedPush struct {
	mod int32
	seq int32
	obj int64
	msg proto.Message
}

type unlockRecordingResponder struct {
	mu     sync.Mutex
	pushes []recordedPush
}

func (r *unlockRecordingResponder) Push(mod, seq int32, obj int64, body proto.Message) error {
	r.mu.Lock()
	r.pushes = append(r.pushes, recordedPush{mod: mod, seq: seq, obj: obj, msg: body})
	r.mu.Unlock()
	return nil
}

func (*unlockRecordingResponder) Reply(xnet.TunnelMessage) error { return nil }

func (r *unlockRecordingResponder) snapshot() []recordedPush {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pushes)
}

func buildSnapshotWithHero2Pieces(t *testing.T, pieceQty uint64) bson.Raw {
	t.Helper()
	loadHeroCatalog()

	u := userobj.NewUser(testHeroUID)
	u.SID = testHeroSID
	u.Version = 1
	u.Basic().Name = testNeighborBasicName
	u.Basic().Gender = 1

	hero, err := object.NewHero(testHeroID)
	require.NoError(t, err)
	hero.Level = 1
	u.HeroList().Heroes[testHeroID] = hero

	if pieceQty > 0 {
		data := gamedata.GetResourceItemData(testHero2PieceID)
		require.NotNil(t, data)
		u.Storage().Items[testHero2PieceID] = storageobj.NewItemInfo(data, pieceQty)
	}

	set, err := core.EncodePlayerSnapshot(u, new(dbv1.UserProto))
	require.NoError(t, err)
	doc := bson.M{"id": testHeroUID, "version": int64(1)}
	maps.Copy(doc, set)
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func newHeroUnlockEnv(t *testing.T, pieceQty uint64) (*core.Manager, *HeroUseCase, *heroCheckpointStore, *domain.HeroDomain) {
	t.Helper()
	loadHeroCatalog()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	node := &heroTestNode{}
	store := &heroCheckpointStore{
		node: node,
		uid:  testHeroUID,
		raw:  buildSnapshotWithHero2Pieces(t, pieceQty),
	}
	m, stop := core.NewManagerWithSID(log, node, userdomain.NewUserDomain(store), startup.ServerID(testHeroSID))
	t.Cleanup(stop)
	heroDo := domain.NewHeroDomain(log)
	uc := NewHeroUseCase(m, log, heroDo, storagedo.NewStorageDomain(log))
	return m, uc, store, heroDo
}

func TestUnlockHeroConstructionFailurePreservesState(t *testing.T) {
	t.Parallel()
	const initPieceQty uint64 = 10
	m, uc, store, _ := newHeroUnlockEnv(t, initPieceQty)

	hero2 := gamedata.GetHeroBaseData(testHero2ID)
	require.NotNil(t, hero2)
	require.NotNil(t, hero2.CostCosts)
	require.Nil(t, gamedata.GetHeroBaseData(testMissingID))

	missingBase := *hero2.BaseDataBaseGen
	missingBase.ID = testMissingID
	missingGen := *hero2.HeroBaseDataGen
	missingGen.BaseDataBaseGen = &missingBase
	missingData := &gamedata.HeroBaseData{HeroBaseDataGen: &missingGen}

	var (
		mu             sync.Mutex
		storageEvents  int
		packEvents     int
		beforeItems    map[int64]uint64
		afterItems     map[int64]uint64
		beforeHeroIDs  []int64
		afterHeroIDs   []int64
		dirty, imm     bool
		unlockErr      error
		unlockedResult *object.Hero
	)
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
		mu.Lock()
		storageEvents++
		mu.Unlock()
		return nil
	})
	m.RegisterEvent(core.EventStoragePackUpdated, func(_ core.Context, _ *life.EventArg) error {
		mu.Lock()
		packEvents++
		mu.Unlock()
		return nil
	})

	responder := new(unlockRecordingResponder)
	err := m.Execute(t.Context(), testHeroUID, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		beforeItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
		beforeHeroIDs = slices.Sorted(maps.Keys(ctx.User().HeroList().Heroes))

		h, notify, callErr := uc.unlockHero(ctx, missingData)
		assert.Nil(t, notify)
		unlockedResult = h
		unlockErr = callErr

		afterItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
		afterHeroIDs = slices.Sorted(maps.Keys(ctx.User().HeroList().Heroes))
		dirty, imm = ctx.Changes()
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, unlockErr, zerrors.ErrGameDataNotFound)
	require.Nil(t, unlockedResult)

	// Balance, heroes, dirty flags, events, and pushes must all remain untouched.
	require.Equal(t, beforeItems, afterItems)
	require.Equal(t, initPieceQty, afterItems[testHero2PieceID])
	require.Equal(t, beforeHeroIDs, afterHeroIDs)
	require.Equal(t, []int64{testHeroID}, afterHeroIDs)
	require.False(t, dirty)
	require.False(t, imm)

	mu.Lock()
	gotStorageEvents, gotPackEvents := storageEvents, packEvents
	mu.Unlock()
	require.Zero(t, gotStorageEvents)
	require.Zero(t, gotPackEvents)
	require.Empty(t, responder.snapshot())

	stats := store.stats()
	require.Equal(t, 1, stats.acquires)
	require.Zero(t, stats.saves)
	require.Equal(t, 1, stats.releases)
	require.Equal(t, int64(1), stats.version)
}

func TestUnlockHeroInsufficientCostDoesNotInstall(t *testing.T) {
	t.Parallel()
	const insufficientQty uint64 = 5
	m, uc, store, _ := newHeroUnlockEnv(t, insufficientQty)

	hero2 := gamedata.GetHeroBaseData(testHero2ID)
	require.NotNil(t, hero2)

	var (
		mu            sync.Mutex
		storageEvents int
		unlockErr     error
		afterItems    map[int64]uint64
		afterHeroIDs  []int64
		dirty         bool
	)
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
		mu.Lock()
		storageEvents++
		mu.Unlock()
		return nil
	})

	responder := new(unlockRecordingResponder)
	err := m.Execute(t.Context(), testHeroUID, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		h, notify, callErr := uc.unlockHero(ctx, hero2)
		assert.Nil(t, h)
		assert.Nil(t, notify)
		unlockErr = callErr
		afterItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
		afterHeroIDs = slices.Sorted(maps.Keys(ctx.User().HeroList().Heroes))
		dirty, _ = ctx.Changes()
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, unlockErr, zerrors.ErrCostInsufficient)
	require.Equal(t, insufficientQty, afterItems[testHero2PieceID])
	require.Equal(t, []int64{testHeroID}, afterHeroIDs)
	require.False(t, dirty)

	mu.Lock()
	gotStorageEvents := storageEvents
	mu.Unlock()
	require.Zero(t, gotStorageEvents)
	require.Empty(t, responder.snapshot())
	require.Zero(t, store.stats().saves)
}

func TestUnlockHeroSuccessSemanticsAndDomainSignature(t *testing.T) {
	t.Parallel()
	const exactCost uint64 = 6
	m, uc, store, heroDo := newHeroUnlockEnv(t, exactCost)

	hero2 := gamedata.GetHeroBaseData(testHero2ID)
	require.NotNil(t, hero2)

	var (
		mu             sync.Mutex
		itemEventCalls int
		gotLevel       int64
		dirty          bool
		dupErr         error
		nilDataErr     error
		afterItems     map[int64]uint64
	)
	m.RegisterEvent(core.EventStorageItemUpdated, func(_ core.Context, _ *life.EventArg) error {
		mu.Lock()
		itemEventCalls++
		mu.Unlock()
		return nil
	})

	responder := new(unlockRecordingResponder)
	err := m.Execute(t.Context(), testHeroUID, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		h, notify, callErr := uc.unlockHero(ctx, hero2)
		if !assert.NoError(t, callErr) || !assert.NotNil(t, h) {
			return callErr
		}
		assert.Equal(t, testHero2ID, h.Id)
		assert.Same(t, h, ctx.User().HeroList().Heroes[testHero2ID])
		assert.Empty(t, responder.snapshot())
		if assert.NotNil(t, notify) {
			notify()
		}
		gotLevel = h.Level

		// Existing HeroDomain.UnlockHero signature remains intact and guards duplicates & nil data.
		_, dupErr = heroDo.UnlockHero(ctx, hero2)
		_, nilDataErr = heroDo.UnlockHero(ctx, nil)

		afterItems = maps.Clone(ctx.User().Storage().EncodeClient().Items)
		dirty, _ = ctx.Changes()
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, hero2.Level, gotLevel)
	require.Error(t, dupErr)
	require.ErrorIs(t, nilDataErr, zerrors.ErrGameDataNotFound)
	require.True(t, dirty)
	require.Zero(t, afterItems[testHero2PieceID])

	mu.Lock()
	gotEvents := itemEventCalls
	mu.Unlock()
	require.Equal(t, 1, gotEvents)

	pushes := responder.snapshot()
	require.GreaterOrEqual(t, len(pushes), 1)
	require.Equal(t, int32(climod.ModuleID_Storage), pushes[0].mod)
	require.Equal(t, int32(cliseq.StorageSeq_PushItemUpdated), pushes[0].seq)
	updatedMsg, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Zero(t, updatedMsg.Items[testHero2PieceID])

	// Verify persistence and cross-generation reload without re-deducting or re-saving.
	afterUnlock := store.stats()
	require.Equal(t, 1, afterUnlock.saves)
	require.Equal(t, int64(2), afterUnlock.version)

	var reloadedLevel int64
	var reloadedHeroCount int
	var reloadedPiece uint64
	err = m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
		u := c.(core.Context).User()
		reloadedHeroCount = len(u.HeroList().Heroes)
		if h := u.HeroList().Heroes[testHero2ID]; h != nil {
			reloadedLevel = h.Level
		}
		if item := u.Storage().Items[testHero2PieceID]; item != nil {
			reloadedPiece = item.Amount()
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, reloadedHeroCount)
	require.Equal(t, hero2.Level, reloadedLevel)
	require.Zero(t, reloadedPiece)
	require.Equal(t, 1, store.stats().saves)
}

func TestHeroDomainUnlockHeroDirect(t *testing.T) {
	t.Parallel()
	m, _, _, heroDo := newHeroUnlockEnv(t, 0)

	hero2 := gamedata.GetHeroBaseData(testHero2ID)
	require.NotNil(t, hero2)

	// Compile-time check that HeroDomain.UnlockHero preserves its existing signature.
	var _ interface {
		UnlockHero(core.Context, *gamedata.HeroBaseData) (*object.Hero, error)
	} = heroDo

	missingBase := *hero2.BaseDataBaseGen
	missingBase.ID = testMissingID
	missingGen := *hero2.HeroBaseDataGen
	missingGen.BaseDataBaseGen = &missingBase
	missingData := &gamedata.HeroBaseData{HeroBaseDataGen: &missingGen}

	err := m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
		ctx := c.(core.Context)

		_, missingErr := heroDo.UnlockHero(ctx, missingData)
		assert.ErrorIs(t, missingErr, zerrors.ErrGameDataNotFound)

		_, nilErr := heroDo.UnlockHero(ctx, nil)
		assert.ErrorIs(t, nilErr, zerrors.ErrGameDataNotFound)

		heroDo.InstallHero(ctx, nil)
		assert.Len(t, ctx.User().HeroList().Heroes, 1)

		hero, unlockErr := heroDo.UnlockHero(ctx, hero2)
		if !assert.NoError(t, unlockErr) || !assert.NotNil(t, hero) {
			return unlockErr
		}
		assert.Equal(t, testHero2ID, hero.Id)
		assert.Equal(t, hero2.Level, hero.Level)
		assert.Same(t, hero, ctx.User().HeroList().Heroes[testHero2ID])

		_, dupErr := heroDo.UnlockHero(ctx, hero2)
		assert.Error(t, dupErr)
		return nil
	})
	require.NoError(t, err)
}
