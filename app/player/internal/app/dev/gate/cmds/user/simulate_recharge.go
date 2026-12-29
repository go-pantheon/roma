package user

import (
	"strconv"

	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	RechargeCentsArg = "Cents"
)

var _ cmds.Commandable = (*SimulateRechargeCommander)(nil)

type SimulateRechargeCommander struct {
	*cmds.BaseCommander
}

func NewSimulateRechargeCommander(uc *biz.DevUseCase) *SimulateRechargeCommander {
	cmd := &SimulateRechargeCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Simulate Recharge",
			"",
			[]*climsg.DevCmdArgProto{
				{Key: RechargeCentsArg, Def: "99"},
			}),
	}

	uc.Register(cmd)

	return cmd
}

func (c *SimulateRechargeCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	sc := &climsg.SCDevExecute{}

	cents, err := strconv.ParseUint(args[RechargeCentsArg], 10, 63)
	if err != nil || cents == 0 {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = "Cents must be a positive decimal integer within the int64 range."

		return sc, nil
	}

	if err := ctx.User().Recharge().AddRecharge(int64(cents)); err != nil {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = life.ErrorMessage(err)

		return sc, nil
	}

	ctx.Changed()

	sc.Code = climsg.SCDevExecute_Succeeded

	return sc, nil
}
