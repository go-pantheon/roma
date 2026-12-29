// Package multicast describes Redis publication results, not player delivery.
package multicast

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/grpc/metadata"
)

const key = "roma-multicast-v1"

var ErrUnavailable = errors.New("multicast report unavailable")

// Missing counts recipients. All other fields count distinct publication endpoints.
type Report struct {
	Missing, Confirmed, Rejected, Unknown int
}

func (r Report) Trailer() metadata.MD {
	return metadata.Pairs(key, fmt.Sprintf("%d,%d,%d,%d", r.Missing, r.Confirmed, r.Rejected, r.Unknown))
}

// Parse preserves the RPC error even when a legacy peer sent no report.
func Parse(md metadata.MD, recipients int, rpcErr error) (Report, error) {
	unavailable := errors.Join(ErrUnavailable, rpcErr)
	values := md.Get(key)
	if len(values) != 1 || recipients <= 0 || len(values[0]) > 83 {
		return Report{}, unavailable
	}
	parts := strings.Split(values[0], ",")
	if len(parts) != 4 {
		return Report{}, unavailable
	}
	var r Report
	remaining := recipients
	for i, dst := range []*int{&r.Missing, &r.Confirmed, &r.Rejected, &r.Unknown} {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 || n > remaining || strconv.Itoa(n) != parts[i] {
			return Report{}, unavailable
		}
		*dst = n
		remaining -= n
	}
	endpoints := r.Confirmed + r.Rejected + r.Unknown
	if endpoints == 0 && r.Missing != recipients {
		return Report{}, unavailable
	}
	failed := endpoints == 0 || r.Rejected > 0 || r.Unknown > 0
	if failed != (rpcErr != nil) {
		return Report{}, unavailable
	}
	return r, rpcErr
}
