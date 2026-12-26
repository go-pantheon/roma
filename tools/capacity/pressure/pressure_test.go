package pressure

import (
	"errors"
	"testing"
)

func TestBoundary(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{63, 64, 65} {
		r, err := replay(t.Context(), depth)
		if depth != 64 {
			if !errors.Is(err, errBoundary) || r.Passed || r.HotPeak != depth {
				t.Fatalf("depth %d: %+v %v", depth, r, err)
			}
			continue
		}
		if err != nil || r.Completed != 64 || r.Remaining != 0 || !r.Passed || r.HotPeak != 64 || r.WaitPeak != 63 || r.RunPeak != 1 ||
			r.KeyFull != 2 || r.KeysFull != 1 || r.Canceled != 1 || len(r.WaitNS) != 63 || r.Cold != 1 || r.Recovered != 1 {
			t.Fatalf("%+v %v", r, err)
		}
		for _, ns := range r.WaitNS {
			if ns <= 0 {
				t.Fatal(ns)
			}
		}
	}
}
