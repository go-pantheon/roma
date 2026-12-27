package sli

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func gatherMap(t *testing.T, reg *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	out := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		out[mf.GetName()] = mf
	}
	return out
}

func TestRecorderConservationAndCardinalityGuard(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := NewRecorder(ServiceRoom, reg)

	// Unknown / dynamic high-cardinality values must fold to "other".
	rec.RecordOK("room_detail", 2*time.Millisecond)
	rec.RecordOK("uid=999999/room_id=123", 3*time.Millisecond)
	rec.RecordRejected("bind", "fenced_or_redirect", time.Millisecond)
	rec.RecordRejected("room_detail", "dynamic_reason_12345", time.Millisecond)
	rec.RecordError("create_room", ClassifyError(context.DeadlineExceeded), 5*time.Millisecond)
	rec.RecordError("leave_room", "unknown_class_xyz", 4*time.Millisecond)

	mfs := gatherMap(t, reg)
	reqMF := mfs["pantheon_service_requests_total"]
	errMF := mfs["pantheon_service_errors_total"]
	rejMF := mfs["pantheon_service_rejections_total"]
	durMF := mfs["pantheon_service_request_duration_seconds"]
	require.NotNil(t, reqMF)
	require.NotNil(t, errMF)
	require.NotNil(t, rejMF)
	require.NotNil(t, durMF)

	var reqTotal, errTotal, rejTotal float64
	var durCount uint64
	allowedLabels := map[string]bool{
		"service": true, "op": true, "outcome": true, "error_class": true, "reason": true,
	}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				require.True(t, allowedLabels[lp.GetName()], "disallowed label %s", lp.GetName())
				require.NotContains(t, lp.GetValue(), "999999")
				require.NotContains(t, lp.GetValue(), "12345")
				require.NotContains(t, lp.GetValue(), "xyz")
			}
		}
	}
	for _, m := range reqMF.GetMetric() {
		reqTotal += m.GetCounter().GetValue()
	}
	for _, m := range errMF.GetMetric() {
		errTotal += m.GetCounter().GetValue()
	}
	for _, m := range rejMF.GetMetric() {
		rejTotal += m.GetCounter().GetValue()
	}
	for _, m := range durMF.GetMetric() {
		durCount += m.GetHistogram().GetSampleCount()
	}
	require.Equal(t, float64(6), reqTotal)
	require.Equal(t, uint64(6), durCount)
	require.Equal(t, float64(2), errTotal)
	require.Equal(t, float64(2), rejTotal)
	require.Equal(t, ErrorTimeout, ClassifyError(status.Error(codes.DeadlineExceeded, "t")))
	require.Equal(t, ErrorUnavailable, ClassifyError(status.Error(codes.Unavailable, "u")))
	require.Equal(t, ErrorInternal, ClassifyError(status.Error(codes.Internal, "i")))
}

func TestSharedFamilySupportsRoomAndPlayerWithoutDuplicateRegistration(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	fam := NewFamily(reg)
	room := fam.Recorder(ServiceRoom)
	player := fam.Recorder(ServicePlayer)
	room.RecordOK("bind", time.Millisecond)
	player.RecordRejected("system", "duplicate", time.Millisecond)
	mfs := gatherMap(t, reg)
	require.NotNil(t, mfs["pantheon_service_requests_total"])
	require.NotNil(t, mfs["pantheon_service_rejections_total"])
}

func countSeriesAndServices(t *testing.T, reg *prometheus.Registry) (int, map[string]int) {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	total := 0
	byService := make(map[string]int)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			n := 1
			if mf.GetType() == dto.MetricType_HISTOGRAM {
				// finite buckets + "+Inf" bucket + _sum + _count
				n = len(m.GetHistogram().GetBucket()) + 3
			}
			total += n
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "service" {
					byService[lp.GetValue()] += n
				}
			}
		}
	}
	return total, byService
}

func TestDefaultSetLazyPerServiceBudgetAndConcurrency(t *testing.T) {
	t.Parallel()

	// 1. Room-only process: <= 286 series and zero player series.
	roomReg := prometheus.NewRegistry()
	roomDS := newDefaultSet(roomReg)
	var wg sync.WaitGroup
	roomRecs := make([]*Recorder, 8)
	for i := range roomRecs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := roomDS.Room()
			r.RecordOK("room_detail", time.Millisecond)
			roomRecs[idx] = r
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(roomRecs); i++ {
		require.Same(t, roomRecs[0], roomRecs[i])
	}
	roomTotal, roomBySvc := countSeriesAndServices(t, roomReg)
	require.LessOrEqual(t, roomTotal, 286)
	require.Equal(t, roomTotal, roomBySvc[ServiceRoom])
	require.Zero(t, roomBySvc[ServicePlayer])

	// 2. Player-only process: <= 122 series and zero room series.
	playerReg := prometheus.NewRegistry()
	playerDS := newDefaultSet(playerReg)
	playerRecs := make([]*Recorder, 8)
	for i := range playerRecs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := playerDS.Player()
			p.RecordOK("player", time.Millisecond)
			playerRecs[idx] = p
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(playerRecs); i++ {
		require.Same(t, playerRecs[0], playerRecs[i])
	}
	playerTotal, playerBySvc := countSeriesAndServices(t, playerReg)
	require.LessOrEqual(t, playerTotal, 122)
	require.Equal(t, playerTotal, playerBySvc[ServicePlayer])
	require.Zero(t, playerBySvc[ServiceRoom])

	// 3. Coexisting Room + Player on the same registry: no duplicate registration, concurrent-safe.
	bothReg := prometheus.NewRegistry()
	bothDS := newDefaultSet(bothReg)
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			bothDS.Room().RecordOK("bind", time.Millisecond)
		}()
		go func() {
			defer wg.Done()
			bothDS.Player().RecordRejected("system", "duplicate", time.Millisecond)
		}()
	}
	wg.Wait()
	bothTotal, bothBySvc := countSeriesAndServices(t, bothReg)
	require.LessOrEqual(t, bothTotal, 286+122)
	require.LessOrEqual(t, bothBySvc[ServiceRoom], 286)
	require.LessOrEqual(t, bothBySvc[ServicePlayer], 122)
	require.Positive(t, bothBySvc[ServiceRoom])
	require.Positive(t, bothBySvc[ServicePlayer])
}

func BenchmarkSLIRecorder(b *testing.B) {
	reg := prometheus.NewRegistry()
	rec := NewRecorder(ServiceRoom, reg)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec.RecordOK("room_detail", 2*time.Millisecond)
	}
}
