package biz

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []capturedLog
}

func (h *captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *captureLogHandler) WithGroup(string) slog.Handler            { return h }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	entry := capturedLog{level: r.Level, msg: r.Message, attrs: make(map[string]string)}
	r.Attrs(func(a slog.Attr) bool {
		entry.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, entry)
	h.mu.Unlock()
	return nil
}

func (h *captureLogHandler) snapshot() []capturedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLog, len(h.records))
	copy(out, h.records)
	return out
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

func TestPoisonAndCapacityBlockedEmitsRateLimitedLogAndMetrics(t *testing.T) {
	t.Parallel()
	ensureDeliveryGamedata(t)

	scope, err := settlement.DeliveryScope("DEV", "local", "roma_player")
	require.NoError(t, err)

	t.Run("unknown_item_rate_limited_and_redacted", func(t *testing.T) {
		t.Parallel()
		reg := prometheus.NewRegistry()
		metrics := newDeliveryBlockMetrics(reg)
		handler := &captureLogHandler{}

		poison := testDeliveryOrder(scope, "tx-poison-secret-999", 17, 1, 1, 99, map[int64]uint64{1: 1000, 99999: 1})
		store := newMemoryDeliveryStore(scope, poison)
		uc := &UserUseCase{
			log:             slog.New(handler),
			storageDo:       storagedo.NewStorageDomain(slog.Default()),
			delivery:        store,
			deliveryMetrics: metrics,
		}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryValid = func() bool { return true }
		baseNow := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

		for i := range 5 {
			c.now = baseNow.Add(time.Duration(i) * time.Second)
			require.NoError(t, uc.deliverPayment(c, true))
		}
		require.Equal(t, float64(5), counterValue(t, metrics.counters[deliveryBlockUnknownItem]))
		require.Equal(t, float64(0), counterValue(t, metrics.counters[deliveryBlockCapacity]))
		recs := handler.snapshot()
		require.Len(t, recs, 1)
		require.Equal(t, slog.LevelWarn, recs[0].level)
		require.Equal(t, "payment delivery blocked", recs[0].msg)
		require.Equal(t, map[string]string{"reason": "unknown_item"}, recs[0].attrs)

		c.now = baseNow.Add(deliveryBlockLogInterval)
		require.NoError(t, uc.deliverPayment(c, true))
		require.Equal(t, float64(6), counterValue(t, metrics.counters[deliveryBlockUnknownItem]))
		require.Len(t, handler.snapshot(), 2)
	})

	t.Run("capacity_blocked_counts_and_clears_on_recovery", func(t *testing.T) {
		t.Parallel()
		reg := prometheus.NewRegistry()
		metrics := newDeliveryBlockMetrics(reg)
		handler := &captureLogHandler{}

		combo := testDeliveryOrder(scope, "tx-cap-1", 17, 1, 1, 99, map[int64]uint64{1: 1000, 3: 50})
		store := newMemoryDeliveryStore(scope, combo)
		uc := &UserUseCase{
			log:             slog.New(handler),
			storageDo:       storagedo.NewStorageDomain(slog.Default()),
			delivery:        store,
			deliveryMetrics: metrics,
		}
		c := newDeliveryTestContext(t.Context(), 17)
		c.user.DeliveryValid = func() bool { return true }
		steak := gamedata.GetResourceItemData(3)
		require.NotNil(t, steak)
		require.NoError(t, c.user.Storage().AddItemAt(steak, 80, c.now))

		require.NoError(t, uc.deliverPayment(c, true))
		c.now = c.now.Add(time.Second)
		require.NoError(t, uc.deliverPayment(c, true))
		require.Equal(t, float64(2), counterValue(t, metrics.counters[deliveryBlockCapacity]))
		recs := handler.snapshot()
		require.Len(t, recs, 1)
		require.Equal(t, map[string]string{"reason": "capacity"}, recs[0].attrs)

		require.NoError(t, c.user.Storage().SubItem(steak, 40))
		c.now = c.now.Add(time.Second)
		require.NoError(t, uc.deliverPayment(c, true))
		require.NotNil(t, c.user.DeliveryPending)
		require.Empty(t, c.user.DeliveryBlockKey)
		require.True(t, c.user.DeliveryBlockLoggedAt.IsZero())
		require.Equal(t, float64(2), counterValue(t, metrics.counters[deliveryBlockCapacity]))
	})
}
