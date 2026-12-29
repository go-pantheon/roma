package user_test

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/user"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/stretchr/testify/require"
)

func TestSimulateRecharge(t *testing.T) {
	t.Parallel()
	uc := biz.NewDevUseCase(nil, slog.New(slog.DiscardHandler))
	user.NewSimulateRechargeCommander(uc)
	ctx := newAdminContext(t)
	execute := func(ctx *adminContext, raw string) *climsg.SCDevExecute {
		t.Helper()
		sc, err := uc.Execute(ctx, user.Mod, "Simulate Recharge", map[string]string{user.RechargeCentsArg: raw})
		require.NoError(t, err)
		return sc
	}
	amount := func() string {
		return ctx.User().Recharge().EncodeServer().(*dbv1.UserRechargeProto).Amount
	}

	require.Equal(t, climsg.SCDevExecute_Succeeded, execute(ctx, "99").Code)
	require.Equal(t, "99/100", amount())
	dirty, _ := ctx.Changes()
	require.True(t, dirty)
	require.Zero(t, ctx.events)
	require.Empty(t, ctx.pushes)

	invalid := newAdminContext(t)
	invalid.player = ctx.player
	for _, raw := range []string{"", "0", "00", "-0", "-1", "+99", " 99", "99 ", "0.99", "0x63", "9_9", "9223372036854775808"} {
		require.Equal(t, climsg.SCDevExecute_ErrArgFormat, execute(invalid, raw).Code, raw)
		require.Equal(t, "99/100", amount(), raw)
		invalid.requireNoEffects(t)
	}
}
