package object

import (
	"testing"
	"time"
)

func TestRecoveryTimeSplits(t *testing.T) {
	t.Parallel()
	start := time.Unix(1700000000, 900000000)
	for end := int64(0); end <= 40; end++ {
		for split := int64(0); split <= end; split++ {
			rec := RecoveryInfo{max: 100, updatedAt: start, recoverPerSec: 0.1}
			first := time.Unix(start.Unix()+split, 0)
			preview, touch := rec.PreviewRecover(first)
			if rec.updatedAt != start || preview != uint64(split/10) || touch != (split >= 10) {
				t.Fatalf("preview at %d: %d, %v, %v", split, preview, touch, rec.updatedAt)
			}
			got := 10 + rec.Recover(first) + rec.Recover(time.Unix(start.Unix()+end, 0))
			if got != 10+uint64(end/10) || rec.updatedAt.Unix() != start.Unix()+end/10*10 {
				t.Fatalf("split=%d end=%d balance=%d checkpoint=%d", split, end, got, rec.updatedAt.Unix())
			}
		}
	}
}

func TestRecoveryFractionalPeriod(t *testing.T) {
	t.Parallel()
	start := time.Unix(1700000000, 0)
	rec := RecoveryInfo{max: 100, updatedAt: start, recoverPerSec: 0.4}
	rec.StartAfterSpend(start.Add(2*time.Second), 100)
	if grant, ok := rec.PreviewRecover(start.Add(3 * time.Second)); !ok || grant != 1 {
		t.Fatalf("fractional recovery after spend: %d, %t", grant, ok)
	}
	now := start.Add(4 * time.Second)
	if got := rec.Recover(now); got != 1 || rec.updatedAt != now || rec.Recover(now.Add(time.Second)) != 0 {
		t.Fatalf("grant=%d timer=%v", got, rec.updatedAt)
	}
}
