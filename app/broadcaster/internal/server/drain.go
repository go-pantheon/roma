package server

import (
	"context"
	"errors"
	"time"

	"github.com/go-pantheon/roma/pkg/admission"
)

// WaitDrain closes admission even if ctx is already canceled. A failed gate
// can still have publishers using Redis, so wait for them within the same limit.
func WaitDrain(ctx context.Context, g *admission.Gate) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	status := g.BeginDrain()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for status.Inflight != 0 || status.Connections != 0 {
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), g.Err())
		case <-ticker.C:
			status = g.Status()
		}
	}
	return g.Err()
}
