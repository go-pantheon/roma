package storage

import (
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds"
	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	SubItemArgItemId = "ItemID"
	SubItemArgAmount = "Amount"
)

var _ cmds.Commandable = (*SubItemCommander)(nil)

type SubItemCommander struct {
	*cmds.BaseCommander

	storageDo *domain.StorageDomain
}

func NewSubItemCommander(uc *biz.DevUseCase, storageDo *domain.StorageDomain) *SubItemCommander {
	c := &SubItemCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Sub Item",
			"",
			[]*climsg.DevCmdArgProto{
				{
					Key: SubItemArgItemId, Def: "1",
				},
				{
					Key: SubItemArgAmount, Def: "1",
				},
			}),
		storageDo: storageDo,
	}

	uc.Register(c)

	return c
}

func (c *SubItemCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	itemId, count, errSC := parsePositiveIDAmount(args[SubItemArgItemId], args[SubItemArgAmount], "itemId")
	if errSC != nil {
		return errSC, nil
	}

	sc := &climsg.SCDevExecute{}

	costs, err := gamedata.TryNewCosts(map[int64]uint64{itemId: count})
	if err != nil {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = life.ErrorMessage(err)

		return sc, nil
	}

	if err = c.storageDo.Cost(ctx, costs); err != nil {
		sc.Message = life.ErrorMessage(err)
		return sc, nil
	}

	sc.Code = climsg.SCDevExecute_Succeeded

	return sc, nil
}
