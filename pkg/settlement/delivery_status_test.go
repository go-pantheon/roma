package settlement

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiagnoseDeliverySnapshotMatrix(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "blue", "player")
	require.NoError(t, err)

	catalog := func(id int64) (uint64, bool) {
		switch id {
		case 1:
			return math.MaxInt64, true
		case 3:
			return 100, true
		default:
			return 0, false
		}
	}

	makeOrder := func(seq, uid int64, tx string, prize map[int64]uint64) Delivery {
		return Delivery{
			Scope:   scope,
			Store:   "GooglePlay",
			TransID: tx,
			UID:     uid,
			Seq:     seq,
			Product: 1,
			Cents:   99,
			Prize:   prize,
		}
	}

	t.Run("empty_queue_and_not_found", func(t *testing.T) {
		t.Parallel()
		rep := DiagnoseDeliverySnapshot(42, scope, 0, nil, nil, true, catalog)
		require.EqualValues(t, 42, rep.UID)
		require.True(t, rep.CatalogChecked)
		require.Zero(t, rep.PendingCount)
		require.Nil(t, rep.Head)
		require.NotNil(t, rep.Order)
		require.False(t, rep.Order.Found)
		require.Equal(t, DeliveryDiagNotFound, rep.Order.Status)
	})

	t.Run("poison_head_blocks_healthy_later_order_without_masking", func(t *testing.T) {
		t.Parallel()
		head := SnapshotDeliveryRow(makeOrder(10, 42, "tx-poison-secret", map[int64]uint64{3: 101}), false, nil)
		later := SnapshotDeliveryRow(makeOrder(11, 42, "tx-later-secret", map[int64]uint64{1: 1000}), false, nil)

		rep := DiagnoseDeliverySnapshot(42, scope, 2, &head, &later, true, catalog)
		require.NotNil(t, rep.Head)
		require.NotNil(t, rep.Head.Seq)
		require.EqualValues(t, 10, *rep.Head.Seq)
		require.Equal(t, DeliveryDiagBlockedPrize, rep.Head.Status)
		require.Equal(t, PrizeDiagExceedsItemMax, rep.Head.PrizeStatus)
		require.True(t, rep.Head.Blocked)
		require.True(t, rep.Head.FrozenOK)

		require.NotNil(t, rep.Order)
		require.True(t, rep.Order.Found)
		require.NotNil(t, rep.Order.Seq)
		require.EqualValues(t, 11, *rep.Order.Seq)
		require.Equal(t, DeliveryDiagBlockedBehindHead, rep.Order.Status)
		require.Equal(t, PrizeDiagOK, rep.Order.PrizeStatus)
		require.True(t, rep.Order.Blocked)
		require.True(t, rep.Order.BlockedByHead)
		require.NotNil(t, rep.Order.HeadSeq)
		require.EqualValues(t, 10, *rep.Order.HeadSeq)

		raw, err := json.Marshal(rep)
		require.NoError(t, err)
		body := string(raw)
		require.NotContains(t, body, "tx-poison-secret")
		require.NotContains(t, body, "tx-later-secret")
		require.NotContains(t, body, scope)
	})

	t.Run("corrupt_head_does_not_mask_later_order", func(t *testing.T) {
		t.Parallel()
		head := SnapshotDeliveryRow(makeOrder(20, 42, "tx-corrupt-head", map[int64]uint64{1: 10}), false, nil)
		head.Digest = "tampered-digest"
		later := SnapshotDeliveryRow(makeOrder(21, 42, "tx-good-later", map[int64]uint64{1: 10}), false, nil)

		rep := DiagnoseDeliverySnapshot(42, scope, 2, &head, &later, true, catalog)
		require.Equal(t, DeliveryDiagCorruptRow, rep.Head.Status)
		require.False(t, rep.Head.FrozenOK)
		require.True(t, rep.Head.Blocked)

		require.Equal(t, DeliveryDiagBlockedBehindHead, rep.Order.Status)
		require.True(t, rep.Order.FrozenOK)
		require.True(t, rep.Order.BlockedByHead)
		require.NotNil(t, rep.Order.HeadSeq)
		require.EqualValues(t, 20, *rep.Order.HeadSeq)
	})

	t.Run("non_positive_head_seq_blocks_later_order_and_preserves_zero_head_seq", func(t *testing.T) {
		t.Parallel()
		for _, badSeq := range []int64{0, -5} {
			head := SnapshotDeliveryRow(makeOrder(badSeq, 42, "tx-bad-seq-head", map[int64]uint64{1: 10}), false, nil)
			later := SnapshotDeliveryRow(makeOrder(8, 42, "tx-good-seq-8", map[int64]uint64{1: 10}), false, nil)
			doneOrder := makeOrder(9, 42, "tx-done-seq-9", map[int64]uint64{1: 10})
			doneRow := SnapshotDeliveryRow(doneOrder, true, &DeliveryProof{
				Order:        doneOrder,
				Version:      3,
				Epoch:        1,
				BootID:       "boot-1",
				ActivationID: "act-1",
			})

			repLater := DiagnoseDeliverySnapshot(42, scope, 2, &head, &later, true, catalog)
			require.NotNil(t, repLater.Head)
			require.NotNil(t, repLater.Head.Seq)
			require.Equal(t, badSeq, *repLater.Head.Seq)
			require.Equal(t, DeliveryDiagCorruptRow, repLater.Head.Status)
			require.True(t, repLater.Head.Blocked)
			require.NotNil(t, repLater.Order)
			require.Equal(t, DeliveryDiagBlockedBehindHead, repLater.Order.Status)
			require.True(t, repLater.Order.Blocked)
			require.True(t, repLater.Order.BlockedByHead)
			require.NotNil(t, repLater.Order.HeadSeq)
			require.Equal(t, badSeq, *repLater.Order.HeadSeq)

			raw, err := json.Marshal(repLater)
			require.NoError(t, err)
			if badSeq == 0 {
				require.Contains(t, string(raw), `"seq":0`)
				require.Contains(t, string(raw), `"head_seq":0`)
			}

			// Querying the non-positive head itself is not marked blocked_by_head.
			repSame := DiagnoseDeliverySnapshot(42, scope, 2, &head, &head, true, catalog)
			require.Equal(t, DeliveryDiagCorruptRow, repSame.Order.Status)
			require.True(t, repSame.Order.Blocked)
			require.False(t, repSame.Order.BlockedByHead)
			require.Nil(t, repSame.Order.HeadSeq)

			// Delivered order is unaffected by non-positive pending head.
			repDone := DiagnoseDeliverySnapshot(42, scope, 2, &head, &doneRow, true, catalog)
			require.Equal(t, DeliveryDiagDelivered, repDone.Order.Status)
			require.True(t, repDone.Order.ProofValid)
			require.False(t, repDone.Order.BlockedByHead)
			require.Nil(t, repDone.Order.HeadSeq)
		}
	})

	t.Run("delivered_valid_proof_survives_catalog_change_or_missing_catalog", func(t *testing.T) {
		t.Parallel()
		order := makeOrder(30, 42, "tx-delivered-secret", map[int64]uint64{999: 500})
		proof := &DeliveryProof{
			Order:        order,
			Version:      7,
			Epoch:        3,
			BootID:       "boot-secret-id",
			ActivationID: "act-secret-id",
		}
		row := SnapshotDeliveryRow(order, true, proof)

		for _, lookup := range []ItemMaxLookup{catalog, nil} {
			rep := DiagnoseDeliverySnapshot(42, scope, 0, nil, &row, true, lookup)
			require.NotNil(t, rep.Order)
			require.Equal(t, DeliveryDiagDelivered, rep.Order.Status)
			require.True(t, rep.Order.ProofValid)
			require.EqualValues(t, 7, rep.Order.ProofVersion)
			require.EqualValues(t, 3, rep.Order.ProofEpoch)
			require.True(t, rep.Order.FrozenOK)

			raw, err := json.Marshal(rep)
			require.NoError(t, err)
			body := string(raw)
			require.NotContains(t, body, "tx-delivered-secret")
			require.NotContains(t, body, "boot-secret-id")
			require.NotContains(t, body, "act-secret-id")
		}
	})

	t.Run("delivered_proof_conflict_and_catalog_unknown_and_cross_uid", func(t *testing.T) {
		t.Parallel()
		order := makeOrder(40, 42, "tx-bad-proof", map[int64]uint64{1: 10})
		badDelivered := SnapshotDeliveryRow(order, true, nil)
		rep := DiagnoseDeliverySnapshot(42, scope, 0, nil, &badDelivered, true, catalog)
		require.Equal(t, DeliveryDiagProofConflict, rep.Order.Status)
		require.False(t, rep.Order.ProofValid)

		// Missing catalog marks valid pending as pending_catalog_unknown while still catching basic poison.
		basicBad := SnapshotDeliveryRow(makeOrder(41, 42, "tx-zero", map[int64]uint64{1: 0}), false, nil)
		goodPending := SnapshotDeliveryRow(makeOrder(42, 42, "tx-ok", map[int64]uint64{1: 10}), false, nil)
		repMissing := DiagnoseDeliverySnapshot(42, scope, 2, &basicBad, &goodPending, true, nil)
		require.False(t, repMissing.CatalogChecked)
		require.Equal(t, DeliveryDiagBlockedPrize, repMissing.Head.Status)
		require.Equal(t, PrizeDiagInvalidBasic, repMissing.Head.PrizeStatus)
		require.Equal(t, DeliveryDiagPendingCatalogUnknown, repMissing.Order.Status)
		require.Equal(t, PrizeDiagCatalogUnknown, repMissing.Order.PrizeStatus)
		require.True(t, repMissing.Order.BlockedByHead)

		// Cross-UID row must never leak.
		otherUIDRow := SnapshotDeliveryRow(makeOrder(50, 99, "tx-other", map[int64]uint64{1: 10}), false, nil)
		repCross := DiagnoseDeliverySnapshot(42, scope, 0, nil, &otherUIDRow, true, catalog)
		require.False(t, repCross.Order.Found)
		require.Equal(t, DeliveryDiagNotFound, repCross.Order.Status)
	})
}
