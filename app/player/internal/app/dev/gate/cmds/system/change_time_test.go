package system_test

import (
	"log/slog"
	"math"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/system"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type timeContext struct {
	life.Context
	player *userobj.User
}

func (c *timeContext) User() *userobj.User { return c.player }

//nolint:paralleltest // Changes the process-wide profile.
func TestChangeTime(t *testing.T) {
	defer profile.Init(profile.ServiceName(), profile.Profile(), profile.Color(), profile.Zone(), profile.Version(), profile.NodeName())
	profile.Init("player", profile.ProfileDev, "blue", 0, "", "")

	synctest.Test(t, func(t *testing.T) {
		uc := biz.NewDevUseCase(nil, slog.New(slog.DiscardHandler))
		system.NewChangeTimeCommander(uc)
		system.NewShowTimeCommander(uc)
		player := userobj.NewUser(17)
		player.Dev().SetTimeOffset(5 * time.Minute)
		now := time.Now()
		execute := func(name string, args map[string]string, changed bool) *climsg.SCDevExecute {
			t.Helper()
			ctx := &timeContext{life.NewContext(t.Context(), new(life.Worker), nil), player}
			sc, err := uc.Execute(ctx, system.Mod, name, args)
			require.NoError(t, err)
			dirty, _ := ctx.Changes()
			require.Equal(t, changed, dirty, "%s %v", name, args)
			require.Equal(t, now, ctx.Now())
			return sc
		}

		sc := execute("Change time", map[string]string{system.ChangeTimeArgMinutes: "30"}, true)
		require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
		require.Equal(t, 35*time.Minute, player.Dev().TimeOffset())
		want := xtime.Format(now.Add(35 * time.Minute))
		require.Contains(t, sc.Message, want)
		show := execute("Show current time", nil, false)
		require.Equal(t, climsg.SCDevExecute_Succeeded, show.Code)
		require.Equal(t, want, show.Message)

		const maxMinutes = math.MaxInt64 / time.Minute
		for _, raw := range []string{"", "-0", "-1", "+30", " 30", "30 ", "1.5", "0x10", "1_0", "9223372036854775808",
			strconv.FormatInt(int64(maxMinutes)+1, 10), strconv.FormatInt(int64(maxMinutes), 10)} {
			sc = execute("Change time", map[string]string{system.ChangeTimeArgMinutes: raw}, false)
			require.Equal(t, climsg.SCDevExecute_ErrArgFormat, sc.Code, raw)
			require.Equal(t, 35*time.Minute, player.Dev().TimeOffset(), raw)
		}

		sc = execute("Change time", map[string]string{system.ChangeTimeArgMinutes: "0"}, true)
		require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
		require.Zero(t, player.Dev().TimeOffset())
		require.Contains(t, sc.Message, xtime.Format(now))

		player.Dev().SetTimeOffset(math.MaxInt64 % time.Minute)
		sc = execute("Change time", map[string]string{system.ChangeTimeArgMinutes: strconv.FormatInt(int64(maxMinutes), 10)}, true)
		require.Equal(t, climsg.SCDevExecute_Succeeded, sc.Code)
		require.Equal(t, time.Duration(math.MaxInt64), player.Dev().TimeOffset())
	})
}
