package sli

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	allowedOrigLabels := map[string]bool{
		"service": true, "op": true, "outcome": true, "error_class": true, "reason": true,
	}
	allowedCloseLabels := map[string]bool{
		"service": true, "stage": true, "cause": true,
	}
	for _, mf := range mfs {
		allowed := allowedOrigLabels
		if mf.GetName() == "pantheon_service_room_stream_closes_total" {
			allowed = allowedCloseLabels
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				require.True(t, allowed[lp.GetName()], "disallowed label %s on %s", lp.GetName(), mf.GetName())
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

	// 1. Room-only process: <= 292 series (<= 286 original four + 6 room stream close) and zero player series.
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
	require.LessOrEqual(t, roomTotal, 292)
	require.Equal(t, roomTotal, roomBySvc[ServiceRoom])
	require.Zero(t, roomBySvc[ServicePlayer])

	origFour, closeOnly := countRoomSeriesSplit(t, roomReg)
	require.LessOrEqual(t, origFour, 286)
	require.Equal(t, 6, closeOnly)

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
	require.LessOrEqual(t, bothTotal, 292+122)
	require.LessOrEqual(t, bothBySvc[ServiceRoom], 292)
	require.LessOrEqual(t, bothBySvc[ServicePlayer], 122)
	require.Positive(t, bothBySvc[ServiceRoom])
	require.Positive(t, bothBySvc[ServicePlayer])
}

func countRoomSeriesSplit(t *testing.T, reg *prometheus.Registry) (origFour, closeOnly int) {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			n := 1
			if mf.GetType() == dto.MetricType_HISTOGRAM {
				n = len(m.GetHistogram().GetBucket()) + 3
			}
			if mf.GetName() == "pantheon_service_room_stream_closes_total" {
				closeOnly += n
			} else {
				origFour += n
			}
		}
	}
	return origFour, closeOnly
}

func TestRoomStreamCloseCountersAndCardinalityGuard(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := NewRecorder(ServiceRoom, reg)

	// Zero-value initialization: all 6 (stage, cause) series exist at 0 before any call.
	origFour, closeOnly := countRoomSeriesSplit(t, reg)
	require.LessOrEqual(t, origFour, 286)
	require.Equal(t, 6, closeOnly)
	mfs := gatherMap(t, reg)
	closeMF := mfs["pantheon_service_room_stream_closes_total"]
	require.NotNil(t, closeMF)
	require.Len(t, closeMF.GetMetric(), 6)
	for _, m := range closeMF.GetMetric() {
		require.Equal(t, float64(0), m.GetCounter().GetValue())
	}

	// Negative: unknown/high-cardinality stage/cause, nil receiver, and Player recorder must be no-ops.
	var nilRec *Recorder
	nilRec.RecordRoomStreamClose(StageFirstFrame, CloseEOF)
	rec.RecordRoomStreamClose("uid=999999", CloseEOF)
	rec.RecordRoomStreamClose(StageFirstFrame, "cause;inject=1")
	rec.RecordRoomStreamClose("", "")

	playerReg := prometheus.NewRegistry()
	playerRec := NewRecorder(ServicePlayer, playerReg)
	playerRec.RecordRoomStreamClose(StageFirstFrame, CloseCanceled)
	playerMFs := gatherMap(t, playerReg)
	require.Nil(t, playerMFs["pantheon_service_room_stream_closes_total"])
	pTotal, _ := countSeriesAndServices(t, playerReg)
	require.LessOrEqual(t, pTotal, 122)

	// Positive: all 6 valid (stage, cause) combinations increment independently.
	for _, stage := range []string{StageFirstFrame, StageMidFragment} {
		for _, cause := range []string{CloseEOF, CloseCanceled, CloseOtherError} {
			rec.RecordRoomStreamClose(stage, cause)
		}
	}

	mfs = gatherMap(t, reg)
	closeMF = mfs["pantheon_service_room_stream_closes_total"]
	require.NotNil(t, closeMF)
	require.Len(t, closeMF.GetMetric(), 6)
	seen := make(map[[2]string]float64, 6)
	for _, m := range closeMF.GetMetric() {
		lbls := make(map[string]string, len(m.GetLabel()))
		for _, lp := range m.GetLabel() {
			lbls[lp.GetName()] = lp.GetValue()
		}
		require.Equal(t, map[string]bool{"service": true, "stage": true, "cause": true}, map[string]bool{
			"service": lbls["service"] == ServiceRoom,
			"stage":   lbls["stage"] != "",
			"cause":   lbls["cause"] != "",
		})
		require.Len(t, lbls, 3)
		seen[[2]string{lbls["stage"], lbls["cause"]}] = m.GetCounter().GetValue()
	}
	for _, stage := range []string{StageFirstFrame, StageMidFragment} {
		for _, cause := range []string{CloseEOF, CloseCanceled, CloseOtherError} {
			require.Equal(t, float64(1), seen[[2]string{stage, cause}])
		}
	}

	// ClassifyStreamClose checks: EOF, context.Canceled, status codes.Canceled, and other errors.
	require.Equal(t, CloseEOF, ClassifyStreamClose(io.EOF))
	require.Equal(t, CloseEOF, ClassifyStreamClose(fmt.Errorf("wrapped: %w", io.EOF)))
	require.Equal(t, CloseCanceled, ClassifyStreamClose(context.Canceled))
	require.Equal(t, CloseCanceled, ClassifyStreamClose(fmt.Errorf("wrapped: %w", context.Canceled)))
	require.Equal(t, CloseCanceled, ClassifyStreamClose(status.Error(codes.Canceled, "canceled")))
	require.Equal(t, CloseOtherError, ClassifyStreamClose(status.Error(codes.Unavailable, "down")))
	require.Equal(t, CloseOtherError, ClassifyStreamClose(status.Error(codes.DeadlineExceeded, "slow")))
	require.Equal(t, CloseOtherError, ClassifyStreamClose(errors.New("boom")))
	require.Equal(t, CloseOtherError, ClassifyStreamClose(nil))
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

func BenchmarkRoomStreamClose(b *testing.B) {
	reg := prometheus.NewRegistry()
	rec := NewRecorder(ServiceRoom, reg)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec.RecordRoomStreamClose(StageFirstFrame, CloseCanceled)
	}
}
