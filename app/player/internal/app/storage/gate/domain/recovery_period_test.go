package domain

import (
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestRecoveryPeriodAndFullSpend(t *testing.T) {
	t.Parallel()
	const base = int64(1700000000)
	for _, tc := range []struct {
		name                        string
		start, first, spend, wantAt int64
	}{
		{"partial", 10, 19, 0, 10},
		{"reaches_cap", 99, 19, 1, 19},
		{"full", 100, 9, 1, 9},
		{"over_cap", 101, 9, 2, 9},
		{"rollback", 100, -1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, row := storageManager(t, bson.M{"items": bson.M{"3": tc.start}, "recovery_infos": bson.M{"3": bson.M{"data_id": int64(3), "updated_at": base}}})
			do := NewStorageDomain(slogDiscard())
			err := m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
				ctx := fixedNowContext{Context: c.(core.Context), now: time.Unix(base+tc.first, 0)}
				if err := do.Recover(ctx); err != nil {
					return err
				}
				return checkRecoverySpend(t, do, ctx, tc.start, tc.spend, base+tc.first)
			})
			require.NoError(t, err)
			require.Equal(t, base+tc.wantAt, row.raw.Lookup("modules", "storage", "storage", "recovery_infos", "3", "updated_at").Int64())
			want := uint64(99)
			if tc.spend == 0 {
				want = 11
			}
			for _, delta := range []int64{9, 10, 5, 10} {
				err = m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
					ctx := fixedNowContext{Context: c.(core.Context), now: time.Unix(base+tc.wantAt+delta, 0)}
					if err := do.Recover(ctx); err != nil {
						return err
					}
					assert.Equal(t, want, ctx.User().Storage().Items[3].Amount())
					return nil
				})
				require.NoError(t, err)
				if delta == 9 {
					want++
				}
			}
		})
	}
}

func TestFirstGrantUsesEventTime(t *testing.T) {
	t.Parallel()
	m, _ := storageManager(t, bson.M{})
	do := NewStorageDomain(slogDiscard())
	prize, err := gamedata.TryNewItemPrize(3, 10)
	require.NoError(t, err)
	require.NoError(t, m.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		ctx := fixedNowContext{Context: c.(core.Context), now: time.Unix(1700000000, 990000000)}
		if err := do.Add(ctx, WithItems(prize)); err != nil {
			return err
		}
		ctx.now = time.Unix(1700000010, 0)
		if err := do.Recover(ctx); err != nil {
			return err
		}
		assert.EqualValues(t, 11, ctx.User().Storage().EncodeClient().Items[3])
		return nil
	}))
}

func checkRecoverySpend(t *testing.T, do *StorageDomain, ctx fixedNowContext, start, spend, now int64) error {
	t.Helper()
	if start >= 100 {
		dirty, _ := ctx.Changes()
		assert.False(t, dirty)
	}
	if spend == 0 {
		return nil
	}
	before := ctx.User().Storage().EncodeClient().RecoveryInfos[3].UpdatedAt
	if start == 99 {
		assert.Equal(t, now, before)
	}
	bad, err := gamedata.TryNewCosts(map[int64]uint64{3: 1, 1: 1})
	if err != nil {
		return err
	}
	_, err = do.Spend(ctx, bad)
	assert.ErrorIs(t, err, zerrors.ErrCostInsufficient)
	assert.Equal(t, before, ctx.User().Storage().EncodeClient().RecoveryInfos[3].UpdatedAt)
	cost, err := gamedata.TryNewCosts(map[int64]uint64{3: uint64(spend)})
	if err != nil {
		return err
	}
	_, err = do.Spend(ctx, cost)
	return err
}
