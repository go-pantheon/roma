package gamedata

import (
	"errors"
	"math"

	"github.com/go-pantheon/roma/pkg/util/weights"
)

type GroupWeights struct {
	*weights.Weights
	count int
}

func TryNewGroupWeights(entries []uint64) (*GroupWeights, error) {
	var total uint64
	values := make([]int64, len(entries))
	for i, weight := range entries {
		if weight > math.MaxUint64-total {
			return nil, errors.New("group weight sum overflows uint64")
		}
		total += weight
		values[i] = int64(i)
	}
	if total == 0 {
		return nil, errors.New("group weight sum must be positive")
	}

	ws, err := weights.TryNewWeights(entries, values)
	if err != nil {
		return nil, err
	}

	return &GroupWeights{
		Weights: ws,
		count:   len(entries),
	}, nil
}

func (w *GroupWeights) matches(n int) bool {
	return w != nil && w.Weights != nil && n > 0 && w.count == n
}
