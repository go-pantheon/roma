package settlement

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDeliveryRecoverRequestValidation(t *testing.T) {
	t.Parallel()

	base := DeliveryRecoverRequest{
		UID:             42,
		Store:           "AppleAppStore",
		TransID:         "tx-1",
		Action:          RecoverActionQuarantine,
		ExpectedVersion: 1,
		Reason:          BlockReasonUnknownItem,
	}
	require.True(t, base.Valid())

	// Unknown reason rejected.
	bad := base
	bad.Reason = "arbitrary_reason"
	require.False(t, bad.Valid())

	// block/quarantine cannot schedule wakeup.
	bad = base
	bad.ScheduleWakeup = true
	require.False(t, bad.Valid())

	// release forbids reason and allows schedule_wakeup.
	rel := base
	rel.Action = RecoverActionRelease
	rel.Reason = ""
	rel.ScheduleWakeup = true
	require.True(t, rel.Valid())

	rel.Reason = BlockReasonUnknownItem
	require.False(t, rel.Valid())

	// ExpectedVersion must be positive.
	bad = base
	bad.ExpectedVersion = 0
	require.False(t, bad.Valid())
}

func TestDiagnoseDeliverySnapshotBlockedAndQuarantined(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)
	ord := Delivery{
		Scope: scope, Store: "AppleAppStore", TransID: "tx-q1",
		UID: 42, Seq: 7, Product: 1, Cents: 99, Prize: map[int64]uint64{1: 1000},
	}
	since := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	reason := BlockReasonUnknownItem

	for _, tc := range []struct {
		state      string
		wantStatus string
	}{
		{deliveryBlocked, DeliveryDiagBlocked},
		{deliveryQuarantined, DeliveryDiagQuarantined},
	} {
		snap := SnapshotDeliveryRow(ord, false, nil)
		snap.State = tc.state
		snap.StateVersion = 2
		snap.BlockReason = &reason
		snap.BlockedSince = &since

		report := DiagnoseDeliverySnapshot(42, scope, 0, nil, &snap, true, nil)
		require.NotNil(t, report.Order)
		require.Equal(t, tc.wantStatus, report.Order.Status)
		require.True(t, report.Order.Blocked)
		require.Equal(t, int64(2), report.Order.StateVersion)
		require.Equal(t, BlockReasonUnknownItem, report.Order.BlockReason)
		require.NotNil(t, report.Order.BlockedSince)
		require.True(t, report.Order.BlockedSince.Equal(since))
	}
}
