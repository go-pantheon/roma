package user

import (
	"fmt"
	"log/slog"
	"maps"

	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds"
	heroobj "github.com/go-pantheon/roma/app/player/internal/app/hero/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
)

var _ cmds.Commandable = (*CreateAdminPlayerCommander)(nil)

type CreateAdminPlayerCommander struct {
	*cmds.BaseCommander

	storageDo *storagedo.StorageDomain
}

func NewAdminPlayerCommander(uc *biz.DevUseCase, storageDo *storagedo.StorageDomain) *CreateAdminPlayerCommander {
	cmd := &CreateAdminPlayerCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Generate Admin Player",
			"",
			[]*climsg.DevCmdArgProto{}),
		storageDo: storageDo,
	}

	uc.Register(cmd)

	return cmd
}

func (c *CreateAdminPlayerCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	u := ctx.User()
	sc := &climsg.SCDevExecute{Code: climsg.SCDevExecute_Succeeded}
	if u.DevAdminInitialized {
		return sc, nil
	}

	heroes, items, err := prepareAdminPlayer(u)
	if err != nil {
		slog.Error("failed to create admin player", "kind", sli.ClassifyError(err))

		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = life.ErrorMessage(err)

		return sc, nil
	}

	if len(items) > 0 {
		if err := c.storageDo.Add(ctx, storagedo.WithItems(items...)); err != nil {
			sc.Code = climsg.SCDevExecute_ErrUnspecified
			sc.Message = life.ErrorMessage(err)
			return sc, nil
		}
	}

	maps.Copy(u.HeroList().Heroes, heroes)
	u.DevAdminInitialized = true
	ctx.ChangedImmediately()

	err = ctx.Push(int32(climod.ModuleID_System), int32(cliseq.SystemSeq_ServerLogout), ctx.UID(),
		&climsg.SCServerLogout{
			Code: climsg.SCServerLogout_Waiting,
		},
	)
	if err != nil {
		sc.Message = "初始化已应用，退出通知失败，请重新登录核对"
	}

	return sc, nil
}

func prepareAdminPlayer(u *userobj.User) (map[int64]*heroobj.Hero, []*gamedata.ItemPrize, error) {
	heroes := make(map[int64]*heroobj.Hero)
	for _, d := range gamedata.GetHeroBaseDataList() {
		if d == nil {
			return nil, nil, fmt.Errorf("%w: HeroBaseData", zerrors.ErrGameDataNotFound)
		}
		if u.HeroList().Heroes[d.ID] != nil {
			continue
		}
		h, err := heroobj.NewHero(d.ID)
		if err != nil {
			return nil, nil, err
		}
		heroes[h.Id] = h
	}

	items := make([]*gamedata.ItemPrize, 0, 3)
	for _, id := range []int64{1, 2, 3} {
		d := gamedata.GetResourceItemData(id)
		if d == nil || d.Id() != id {
			return nil, nil, fmt.Errorf("%w: itemID=%d", zerrors.ErrGameDataNotFound, id)
		}
		var balance uint64
		if item := u.Storage().Items[id]; item != nil {
			balance = item.Amount()
		}
		if target := min(d.Max(), 100_000_000); balance < target {
			items = append(items, gamedata.NewItemPrize(d, target-balance))
		}
	}
	return heroes, items, nil
}
