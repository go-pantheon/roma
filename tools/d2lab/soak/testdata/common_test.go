package room

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type footprint struct {
	heap, routines, fd int64
}

func footprintNow(t *testing.T) footprint {
	t.Helper()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	entries, err := os.ReadDir("/dev/fd")
	require.NoError(t, err)
	return footprint{int64(m.HeapAlloc), int64(runtime.NumGoroutine()), int64(len(entries))}
}

func (f footprint) within(limit footprint) bool {
	return f.heap <= limit.heap && f.routines <= limit.routines && f.fd <= limit.fd
}

func resource(t *testing.T, phase string, baseline, limit footprint) footprint {
	t.Helper()
	now := footprintNow(t)
	delta := footprint{now.heap - baseline.heap, now.routines - baseline.routines, now.fd - baseline.fd}
	fmt.Printf("SOAK resources phase=%s gc_heap_bytes=%d goroutines=%d fd=%d delta_heap=%d delta_goroutines=%d delta_fd=%d\n",
		phase, now.heap, now.routines, now.fd, delta.heap, delta.routines, delta.fd)
	require.True(t, delta.within(limit), "resource growth exceeded %+v", limit)
	return now
}

func duration(t *testing.T) (int, int) {
	t.Helper()
	seconds, err := strconv.Atoi(os.Getenv("SOAK_SECONDS"))
	require.NoError(t, err)
	require.Positive(t, seconds)
	window := 30
	if seconds < 30 {
		window = 10
	}
	require.Zero(t, seconds%window)
	return seconds, window
}

func width(w int) int {
	if os.Getenv("SOAK_STEPS") == "1" {
		return [...]int{4, 16, 32}[w]
	}
	return 4
}

func afterDrain(t *testing.T, base footprint) {
	t.Helper()
	time.Sleep(500 * time.Millisecond)
	resource(t, "drained", base, footprint{16 << 20, 12, 6})
}
