package domain

import (
	"context"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
)

type testPrincipal struct {
	context.Context
	uid int64
}

func (p testPrincipal) UID() int64 { return p.uid }

type panicOrderRepo struct{}

func (panicOrderRepo) InsertIfAbsent(context.Context, Order) error {
	panic("unexpected InsertIfAbsent in multi-SID mode")
}

func (panicOrderRepo) Get(context.Context, pkg.Store, string) (Order, error) {
	panic("unexpected Get in multi-SID mode")
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestLegacyRechargeDomainRejectedInMultiSIDMode(t *testing.T) {
	p := testPrincipal{Context: t.Context(), uid: 17}
	arg := &climsg.RechargeParamProto{ProductId: 1, Store: string(pkg.StoreApple), Payload: []byte("receipt")}
	do := &RechargeDomain{repo: panicOrderRepo{}}

	t.Setenv(startup.EnvMultiSID, "0")
	_, err := do.VerifyRecharge(p, arg, 1, "tx-1")
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)
	_, err = GetEntitlement(p, panicOrderRepo{}, pkg.StoreApple, "tx-1")
	require.ErrorIs(t, err, startup.ErrInvalidMultiSID)

	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)
		_, err = do.VerifyRecharge(p, arg, 1, "tx-1")
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
		_, err = GetEntitlement(p, panicOrderRepo{}, pkg.StoreApple, "tx-1")
		require.ErrorIs(t, err, startup.ErrMultiSIDForbidden)
	}
}
