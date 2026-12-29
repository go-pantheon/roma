package user_test

import (
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/user"
	heroobj "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var loadCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../../../../../gen/gamedata/json") })

type adminContext struct {
	life.Context
	player    *userobj.User
	events    int
	pushes    []proto.Message
	logoutErr error
}

func newAdminContext(t *testing.T) *adminContext {
	t.Helper()
	loadCatalog()
	return &adminContext{
		Context: life.NewContext(t.Context(), new(life.Worker), nil),
		player:  userobj.NewUser(17),
	}
}

func (c *adminContext) User() *userobj.User { return c.player }
func (c *adminContext) UID() int64          { return c.player.ID }

func (c *adminContext) EmitEvent(life.WorkerEventType, ...life.WithArg) error {
	c.events++
	return nil
}

func (c *adminContext) Push(mod, seq int32, obj int64, msg proto.Message) error {
	c.pushes = append(c.pushes, msg)
	if mod == int32(climod.ModuleID_System) && seq == int32(cliseq.SystemSeq_ServerLogout) && obj == c.UID() {
		return c.logoutErr
	}
	return nil
}

func (c *adminContext) execute(t *testing.T) *climsg.SCDevExecute {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	uc := biz.NewDevUseCase(nil, logger)
	user.NewAdminPlayerCommander(uc, storagedo.NewStorageDomain(logger))
	sc, err := uc.Execute(c, user.Mod, "Generate Admin Player", nil)
	require.NoError(t, err)
	require.NotNil(t, sc)
	return sc
}

func (c *adminContext) requireNoEffects(t *testing.T) {
	t.Helper()
	dirty, immediate := c.Changes()
	require.False(t, dirty)
	require.False(t, immediate)
	require.Zero(t, c.events)
	require.Empty(t, c.pushes)
}

func TestCreateAdminPlayerNew(t *testing.T) {
	t.Parallel()
	ctx := newAdminContext(t)
	sc := ctx.execute(t)
	require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
	require.Empty(t, sc.Message)
	require.True(t, ctx.player.DevAdminInitialized)
	dirty, immediate := ctx.Changes()
	require.True(t, dirty)
	require.True(t, immediate)
	for _, d := range gamedata.GetHeroBaseDataList() {
		want, err := heroobj.NewHero(d.ID)
		require.NoError(t, err)
		require.Equal(t, want, ctx.player.HeroList().Heroes[d.ID])
	}
	want := map[int64]uint64{1: 100_000_000, 2: 100_000_000, 3: 100}
	require.Equal(t, want, ctx.player.Storage().EncodeClient().Items)
	require.NotNil(t, ctx.player.Storage().RecoveryInfos[3])
	require.Equal(t, 1, ctx.events)
	require.Len(t, ctx.pushes, 2)
	require.Equal(t, want, ctx.pushes[0].(*climsg.SCPushItemUpdated).Items)
	require.Equal(t, climsg.SCServerLogout_Waiting, ctx.pushes[1].(*climsg.SCServerLogout).Code)
}

func TestCreateAdminPlayerPreservesProgressAndSkipsRetry(t *testing.T) {
	t.Parallel()
	ctx := newAdminContext(t)
	u := ctx.player
	hero := &heroobj.Hero{Id: 1, Level: 42, Skills: map[int64]int64{101: 7}, Equips: []int64{91, 92}}
	u.HeroList().Heroes[1] = hero
	before := hero.EncodeClient()
	st := u.Storage()
	require.NoError(t, st.AddItem(gamedata.GetResourceItemData(1), 23))
	require.NoError(t, st.AddItem(gamedata.GetResourceItemData(2), 100_000_007))
	st.Items[3] = storageobj.NewItemInfo(gamedata.GetResourceItemData(3), 101)
	ctx.logoutErr = errors.New("logout unavailable")

	sc := ctx.execute(t)
	require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
	require.Equal(t, "初始化已应用，退出通知失败，请重新登录核对", sc.Message)
	require.True(t, u.DevAdminInitialized)
	_, immediate := ctx.Changes()
	require.True(t, immediate)
	require.Same(t, hero, u.HeroList().Heroes[1])
	require.Equal(t, before, hero.EncodeClient())
	require.NotNil(t, u.HeroList().Heroes[2])
	require.Equal(t, map[int64]uint64{1: 100_000_000, 2: 100_000_007, 3: 101}, st.EncodeClient().Items)
	require.Len(t, ctx.pushes, 2)
	require.Equal(t, map[int64]uint64{1: 100_000_000}, ctx.pushes[0].(*climsg.SCPushItemUpdated).Items)

	require.NoError(t, st.SubItem(gamedata.GetResourceItemData(1), 9))
	delete(u.HeroList().Heroes, 2)
	retry := newAdminContext(t)
	retry.player = u
	sc = retry.execute(t)
	require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
	require.Empty(t, sc.Message)
	retry.requireNoEffects(t)
	require.Equal(t, uint64(99_999_991), st.Items[1].Amount())
	require.NotContains(t, u.HeroList().Heroes, int64(2))
}

func TestCreateAdminPlayerFullSkipsAdd(t *testing.T) {
	t.Parallel()
	ctx := newAdminContext(t)
	st := ctx.player.Storage()
	for id, amount := range map[int64]uint64{1: 100_000_000, 2: 100_000_000, 3: 100} {
		require.NoError(t, st.AddItem(gamedata.GetResourceItemData(id), amount))
	}
	st.RecoveryInfos[3] = nil // Storage.Add would fail during recovery.
	require.Equal(t, climsg.SCDevExecute_Succeeded, ctx.execute(t).Code)
	require.True(t, ctx.player.DevAdminInitialized)
	require.NotEmpty(t, ctx.player.HeroList().Heroes)
	_, immediate := ctx.Changes()
	require.True(t, immediate)
	require.Zero(t, ctx.events)
	require.Len(t, ctx.pushes, 1)
	require.IsType(t, &climsg.SCServerLogout{}, ctx.pushes[0])
}

func TestCreateAdminPlayerAddFailure(t *testing.T) {
	t.Parallel()
	ctx := newAdminContext(t)
	st := ctx.player.Storage()
	st.RecoveryInfos[3] = nil
	require.Equal(t, climsg.SCDevExecute_ErrUnspecified, ctx.execute(t).Code)
	ctx.requireNoEffects(t)
	require.False(t, ctx.player.DevAdminInitialized)
	require.Empty(t, ctx.player.HeroList().Heroes)
	require.Empty(t, st.Items)
	delete(st.RecoveryInfos, 3)
	require.Equal(t, climsg.SCDevExecute_Succeeded, ctx.execute(t).Code)
	require.True(t, ctx.player.DevAdminInitialized)
}

//nolint:paralleltest // Each case temporarily changes a shared catalog entry.
func TestCreateAdminPlayerInvalidCatalog(t *testing.T) {
	loadCatalog()
	for name, id := range map[string]*int64{
		"hero": &gamedata.GetHeroBaseData(2).ID,
		"item": &gamedata.GetResourceItemData(3).ID,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := newAdminContext(t)
			original := *id
			defer func() { *id = original }()
			*id = -1
			require.Equal(t, climsg.SCDevExecute_ErrArgFormat, ctx.execute(t).Code)
			ctx.requireNoEffects(t)
			require.False(t, ctx.player.DevAdminInitialized)
			require.Empty(t, ctx.player.HeroList().Heroes)
			require.Empty(t, ctx.player.Storage().Items)
		})
	}
}
