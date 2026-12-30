package biz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userdomain "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	testHeroUID           int64  = 17
	testHeroSID           int64  = 5
	testHeroID            int64  = 1
	testUnrelatedItemID   int64  = 2
	testSteakItemID       int64  = 3
	testHeroPieceItemID   int64  = 4
	testUnrelatedItemQty  uint64 = 77
	testUpgradeSteakCost  uint64 = 20
	testUpgradePieceCost  uint64 = 2
	testHeroSkillID       int64  = 101
	testHeroSkillLevel    int64  = 3
	testHeroEquipID       int64  = 901
	testNeighborBasicName        = "captain"
)

var loadHeroCatalog = sync.OnceFunc(func() {
	gamedata.Load("../../../../../../../gen/gamedata/json")
})

type heroTestNode struct{ retired atomic.Bool }

func (*heroTestNode) BootID() string                                { return "hero-node" }
func (n *heroTestNode) Valid() bool                                 { return !n.retired.Load() }
func (n *heroTestNode) Retire()                                     { n.retired.Store(true) }
func (n *heroTestNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

// heroCheckpointStore keeps only serialized BSON across worker activations so
// reload checks exercise true cross-generation persistence, token, and version guards.
type heroCheckpointStore struct {
	mu       sync.Mutex
	node     *heroTestNode
	uid      int64
	raw      bson.Raw
	token    ownership.Token
	acquires int
	saves    int
	releases int
}

func (s *heroCheckpointStore) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() {
		return ownership.Token{}, nil, ownership.ErrFenced
	}
	if id != s.uid || len(s.raw) == 0 {
		return ownership.Token{}, nil, ownership.ErrMissing
	}
	if create != nil {
		return ownership.Token{}, nil, errors.New("unexpected create on pre-existing player snapshot")
	}
	s.acquires++
	s.token = ownership.Token{
		Epoch:        int64(s.acquires),
		BootID:       s.node.BootID(),
		ActivationID: fmt.Sprintf("act-%d", s.acquires),
	}
	return s.token, bytes.Clone(s.raw), nil
}

func (s *heroCheckpointStore) Valid(token ownership.Token) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.Valid() && token.BootID != "" && s.token == token
}

func (s *heroCheckpointStore) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() || id != s.uid || token.BootID == "" || s.token != token {
		return ownership.ErrFenced
	}
	if s.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	for _, forbidden := range []string{"id", "_id", "version", "ownership"} {
		if _, exists := set[forbidden]; exists {
			return fmt.Errorf("illegal player snapshot key %q", forbidden)
		}
	}
	doc := bson.M{"id": id, "version": version + 1}
	maps.Copy(doc, set)
	raw, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	s.raw = raw
	s.saves++
	return nil
}

func (s *heroCheckpointStore) Release(_ context.Context, id int64, token ownership.Token, version int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.node.Valid() || id != s.uid || token.BootID == "" || s.token != token {
		return ownership.ErrFenced
	}
	if s.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	s.token.BootID = ""
	s.releases++
	return nil
}

type storeStats struct {
	acquires int
	saves    int
	releases int
	epoch    int64
	version  int64
}

func (s *heroCheckpointStore) stats() storeStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return storeStats{
		acquires: s.acquires,
		saves:    s.saves,
		releases: s.releases,
		epoch:    s.token.Epoch,
		version:  s.raw.Lookup("version").Int64(),
	}
}

func (s *heroCheckpointStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}

func buildStoredHeroSnapshot(t *testing.T, steakQty, pieceQty uint64) bson.Raw {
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
	hero.Skills[testHeroSkillID] = testHeroSkillLevel
	hero.Equips = []int64{testHeroEquipID}
	u.HeroList().Heroes[testHeroID] = hero

	// Populate items directly with an empty RecoveryInfos map to isolate
	// Steak auto-recovery, and omit item 5 to isolate Hero 2 auto-unlock.
	storage := u.Storage()
	for id, qty := range map[int64]uint64{
		testUnrelatedItemID: testUnrelatedItemQty,
		testSteakItemID:     steakQty,
		testHeroPieceItemID: pieceQty,
	} {
		data := gamedata.GetResourceItemData(id)
		require.NotNil(t, data)
		storage.Items[id] = storageobj.NewItemInfo(data, qty)
	}

	set, err := core.EncodePlayerSnapshot(u, new(dbv1.UserProto))
	require.NoError(t, err)
	doc := bson.M{"id": testHeroUID, "version": int64(1)}
	maps.Copy(doc, set)
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func newHeroUpgradeEnv(t *testing.T, steakQty, pieceQty uint64) (*core.Manager, *HeroUseCase, *heroCheckpointStore) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	node := &heroTestNode{}
	store := &heroCheckpointStore{
		node: node,
		uid:  testHeroUID,
		raw:  buildStoredHeroSnapshot(t, steakQty, pieceQty),
	}
	m, stop := core.NewManagerWithSID(log, node, userdomain.NewUserDomain(store), startup.ServerID(testHeroSID))
	t.Cleanup(stop)
	uc := NewHeroUseCase(m, log, domain.NewHeroDomain(log), storagedo.NewStorageDomain(log))
	return m, uc, store
}

type reloadedHeroView struct {
	heroCount     int
	hero1Level    int64
	hero1Skills   map[int64]int64
	hero1Equips   []int64
	items         map[int64]uint64
	recoveryCount int
	basicName     string
	basicGender   int32
}

func reloadHeroView(t *testing.T, m *core.Manager) reloadedHeroView {
	t.Helper()
	var view reloadedHeroView
	err := m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
		u := c.(core.Context).User()
		view.heroCount = len(u.HeroList().Heroes)
		if h := u.HeroList().Heroes[testHeroID]; h != nil {
			view.hero1Level = h.Level
			view.hero1Skills = maps.Clone(h.Skills)
			view.hero1Equips = slices.Clone(h.Equips)
		}
		view.items = u.Storage().EncodeClient().Items
		view.recoveryCount = len(u.Storage().RecoveryInfos)
		view.basicName = u.Basic().Name
		view.basicGender = u.Basic().Gender
		return nil
	})
	require.NoError(t, err)
	return view
}

func TestHeroLevelUpgradeCheckpointAndReload(t *testing.T) {
	t.Parallel()
	const (
		initSteak uint64 = 25
		initPiece uint64 = 5
	)
	m, uc, store := newHeroUpgradeEnv(t, initSteak, initPiece)

	var (
		sc              *climsg.SCHeroLevelUpgrade
		dirty           bool
		immediate       bool
		savesInCallback int
	)
	// ExecuteEvent with no session triggers the checkpoint on worker exit;
	// this verifies dirty-coalesced persistence without claiming periodic tick duration.
	err := m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
		ctx := c.(core.Context)
		var callErr error
		sc, callErr = uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
		if callErr != nil {
			return callErr
		}
		dirty, immediate = ctx.Changes()
		savesInCallback = store.saveCount()
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, sc)
	require.Equal(t, climsg.SCHeroLevelUpgrade_Succeeded, sc.Code)
	require.NotNil(t, sc.Hero)
	require.Equal(t, testHeroID, sc.Hero.Id)
	require.Equal(t, int64(2), sc.Hero.Level)
	require.True(t, dirty)
	require.False(t, immediate)
	require.Zero(t, savesInCallback)

	afterUpgrade := store.stats()
	require.Equal(t, 1, afterUpgrade.acquires)
	require.Equal(t, 1, afterUpgrade.saves)
	require.Equal(t, 1, afterUpgrade.releases)
	require.Equal(t, int64(1), afterUpgrade.epoch)
	require.Equal(t, int64(2), afterUpgrade.version)

	// Stale generation token and stale version must both be fenced.
	staleToken := ownership.Token{Epoch: 1, BootID: "hero-node", ActivationID: "act-1"}
	require.ErrorIs(t, store.Save(t.Context(), testHeroUID, staleToken, 1, bson.M{}), ownership.ErrFenced)

	view := reloadHeroView(t, m)
	afterReload := store.stats()
	require.Equal(t, 2, afterReload.acquires)
	require.Equal(t, 1, afterReload.saves)
	require.Equal(t, 2, afterReload.releases)
	require.Equal(t, int64(2), afterReload.epoch)
	require.Equal(t, int64(2), afterReload.version)

	require.Equal(t, 1, view.heroCount)
	require.Equal(t, int64(2), view.hero1Level)
	require.Equal(t, map[int64]int64{testHeroSkillID: testHeroSkillLevel}, view.hero1Skills)
	require.Equal(t, []int64{testHeroEquipID}, view.hero1Equips)
	require.Equal(t, map[int64]uint64{
		testUnrelatedItemID: testUnrelatedItemQty,
		testSteakItemID:     initSteak - testUpgradeSteakCost,
		testHeroPieceItemID: initPiece - testUpgradePieceCost,
	}, view.items)
	require.Zero(t, view.recoveryCount)
	require.Equal(t, testNeighborBasicName, view.basicName)
	require.Equal(t, int32(1), view.basicGender)
}

func TestHeroLevelUpgradeInsufficientMaterials(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		steakQty uint64
		pieceQty uint64
	}{
		{name: "missing_steak_item3", steakQty: testUpgradeSteakCost - 1, pieceQty: 5},
		{name: "missing_piece_item4", steakQty: 25, pieceQty: testUpgradePieceCost - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, uc, store := newHeroUpgradeEnv(t, tc.steakQty, tc.pieceQty)

			var (
				sc        *climsg.SCHeroLevelUpgrade
				dirty     bool
				immediate bool
				memLevel  int64
				memItems  map[int64]uint64
			)
			err := m.ExecuteEvent(t.Context(), testHeroUID, func(c life.Context) error {
				ctx := c.(core.Context)
				var callErr error
				sc, callErr = uc.HeroLevelUpgrade(ctx, &climsg.CSHeroLevelUpgrade{HeroId: testHeroID})
				if callErr != nil {
					return callErr
				}
				dirty, immediate = ctx.Changes()
				memLevel = ctx.User().HeroList().Heroes[testHeroID].Level
				memItems = ctx.User().Storage().EncodeClient().Items
				return nil
			})
			require.NoError(t, err)
			require.NotNil(t, sc)
			require.Equal(t, climsg.SCHeroLevelUpgrade_ErrCostNotEnough, sc.Code)
			require.Nil(t, sc.Hero)
			require.False(t, dirty)
			require.False(t, immediate)
			require.Equal(t, int64(1), memLevel)
			wantItems := map[int64]uint64{
				testUnrelatedItemID: testUnrelatedItemQty,
				testSteakItemID:     tc.steakQty,
				testHeroPieceItemID: tc.pieceQty,
			}
			require.Equal(t, wantItems, memItems)

			afterAttempt := store.stats()
			require.Equal(t, 1, afterAttempt.acquires)
			require.Zero(t, afterAttempt.saves)
			require.Equal(t, 1, afterAttempt.releases)
			require.Equal(t, int64(1), afterAttempt.epoch)
			require.Equal(t, int64(1), afterAttempt.version)

			view := reloadHeroView(t, m)
			afterReload := store.stats()
			require.Equal(t, 2, afterReload.acquires)
			require.Zero(t, afterReload.saves)
			require.Equal(t, 2, afterReload.releases)
			require.Equal(t, int64(2), afterReload.epoch)
			require.Equal(t, int64(1), afterReload.version)

			require.Equal(t, 1, view.heroCount)
			require.Equal(t, int64(1), view.hero1Level)
			require.Equal(t, map[int64]int64{testHeroSkillID: testHeroSkillLevel}, view.hero1Skills)
			require.Equal(t, []int64{testHeroEquipID}, view.hero1Equips)
			require.Equal(t, wantItems, view.items)
			require.Zero(t, view.recoveryCount)
			require.Equal(t, testNeighborBasicName, view.basicName)
			require.Equal(t, int32(1), view.basicGender)
		})
	}
}
