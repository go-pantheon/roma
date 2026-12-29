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

var _ cmds.Commandable = (*AddPackCommander)(nil)

const (
	AddPackArgItemId = "ItemID"
	AddPackArgAmount = "Amount"
)

type AddPackCommander struct {
	*cmds.BaseCommander

	storageDo *domain.StorageDomain
}

func NewAddPackCommander(uc *biz.DevUseCase, storageDo *domain.StorageDomain) *AddPackCommander {
	c := &AddPackCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Add Pack",
			"",
			[]*climsg.DevCmdArgProto{
				{
					Key: AddPackArgItemId, Def: "1",
				},
				{
					Key: AddPackArgAmount, Def: "1",
				},
			}),
		storageDo: storageDo,
	}

	uc.Register(c)

	return c
}

func (c *AddPackCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	packId, count, errSC := parsePositiveIDAmount(args[AddPackArgItemId], args[AddPackArgAmount], "packId")
	if errSC != nil {
		return errSC, nil
	}

	sc := &climsg.SCDevExecute{}

	prizes, err := gamedata.TryNewPackPrize(packId, count)
	if err != nil {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = life.ErrorMessage(err)

		return sc, nil
	}

	if err = c.storageDo.Add(ctx, domain.WithPacks(prizes)); err != nil {
		sc.Message = life.ErrorMessage(err)
		return sc, nil
	}

	sc.Code = climsg.SCDevExecute_Succeeded

	return sc, nil
}
