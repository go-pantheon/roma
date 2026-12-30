package service

import (
	"log/slog"
	"testing"

	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/recharge/v1"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestRechargeAdminServiceRejectedInMultiSIDMode(t *testing.T) {
	svc := NewRechargeAdmin(slog.Default(), nil)

	assertFailedPrecondition := func(err error) {
		t.Helper()
		require.Error(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}

	t.Setenv(startup.EnvMultiSID, "0")
	_, err := svc.GetOrderList(t.Context(), &adminv1.GetOrderListRequest{})
	assertFailedPrecondition(err)

	t.Setenv(startup.EnvMultiSID, "1")
	for _, sid := range []string{"1", "7"} {
		t.Setenv(startup.EnvServerID, sid)
		_, err = svc.GetOrderList(t.Context(), &adminv1.GetOrderListRequest{})
		assertFailedPrecondition(err)
		_, err = svc.GetOrderById(t.Context(), &adminv1.GetOrderByIdRequest{Store: "apple", TransId: "tx-1"})
		assertFailedPrecondition(err)
		_, err = svc.UpdateOrderAckStateById(t.Context(), &adminv1.UpdateOrderAckStateByIdRequest{Store: "apple", TransId: "tx-1"})
		assertFailedPrecondition(err)
	}
}
