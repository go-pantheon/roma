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
	SubPackArgItemId = "ItemID"
	SubPackArgAmount = "Amount"
)

var _ cmds.Commandable = (*SubPackCommander)(nil)

type SubPackCommander struct {
	*cmds.BaseCommander

	storageDo *domain.StorageDomain
}

func NewSubPackCommander(uc *biz.DevUseCase, storageDo *domain.StorageDomain) *SubPackCommander {
	c := &SubPackCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Sub Pack",
			"",
			[]*climsg.DevCmdArgProto{
				{
					Key: SubPackArgItemId, Def: "1",
				},
				{
					Key: SubPackArgAmount, Def: "1",
				},
			}),
		storageDo: storageDo,
	}

	uc.Register(c)

	return c
}

func (c *SubPackCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	packId, count, errSC := parsePositiveIDAmount(args[SubPackArgItemId], args[SubPackArgAmount], "packId")
	if errSC != nil {
		return errSC, nil
	}

	sc := &climsg.SCDevExecute{}

	packPrize, err := gamedata.TryNewPackPrize(packId, count)
	if err != nil {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = life.ErrorMessage(err)

		return sc, nil
	}

	if err = c.storageDo.SubPack(ctx, packPrize.Data(), packPrize.Amount()); err != nil {
		sc.Message = life.ErrorMessage(err)
		return sc, nil
	}

	sc.Code = climsg.SCDevExecute_Succeeded

	return sc, nil
}
