package system

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds"
	devobj "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

var _ cmds.Commandable = (*ChangeTimeCommander)(nil)

const (
	ChangeTimeArgMinutes = "Minutes"
)

type ChangeTimeCommander struct {
	*cmds.BaseCommander
}

func NewChangeTimeCommander(uc *biz.DevUseCase) *ChangeTimeCommander {
	cmd := &ChangeTimeCommander{
		BaseCommander: cmds.NewBaseCommander(
			Mod,
			"Change time",
			"Only increase, 0 to reset.",
			[]*climsg.DevCmdArgProto{
				{
					Key: ChangeTimeArgMinutes, Def: "30",
				},
			}),
	}

	uc.Register(cmd)

	return cmd
}

func (c *ChangeTimeCommander) Func(ctx core.Context, args map[string]string) (*climsg.SCDevExecute, error) {
	sc := &climsg.SCDevExecute{}

	minutes, err := strconv.ParseUint(args[ChangeTimeArgMinutes], 10, 63)
	if err != nil || minutes > math.MaxInt64/uint64(time.Minute) {
		sc.Code = climsg.SCDevExecute_ErrArgFormat
		sc.Message = "Minutes must be a non-negative decimal integer within the duration limit."

		return sc, nil
	}

	user := ctx.User()
	dev := user.Dev()
	if minutes == 0 {
		dev.ResetTimeOffset()
	} else {
		dur := time.Duration(minutes) * time.Minute
		if dev.TimeOffset() > math.MaxInt64-dur {
			sc.Code = climsg.SCDevExecute_ErrArgFormat
			sc.Message = "Total time offset exceeds the duration limit."

			return sc, nil
		}
		dev.SetTimeOffset(dur)
	}

	ctx.Changed(devobj.ModuleKey)

	sc.Code = climsg.SCDevExecute_Succeeded
	sc.Message = fmt.Sprintf("New time is changed to %s. Offset to %.2fm", xtime.Format(user.Now()), dev.TimeOffset().Minutes())

	return sc, nil
}
