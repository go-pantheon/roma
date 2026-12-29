package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

type drainNode struct{ retired bool }

func (*drainNode) BootID() string                                { return "test" }
func (n *drainNode) Valid() bool                                 { return !n.retired }
func (n *drainNode) Retire()                                     { n.retired = true }
func (n *drainNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

func TestWaitDrain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lost bool
		wait time.Duration
		want error
	}{
		{"done", false, 0, nil},
		{"lost while publishing", true, 0, ownership.ErrFenced},
		{"caller deadline", false, time.Second, context.DeadlineExceeded},
		{"bounded without caller deadline", false, 30 * time.Second, context.DeadlineExceeded},
		{"lost and stuck", true, 30 * time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				node := new(drainNode)
				g := admission.New(node)
				g.Refresh(t.Context(), func(context.Context) error { return nil })
				release := make(chan struct{})
				publish := g.Unary(func(context.Context, any) (any, error) {
					<-release
					return nil, nil
				})
				done := make(chan error, 1)
				go func() {
					_, err := publish(t.Context(), nil)
					done <- err
				}()
				synctest.Wait()
				require.Equal(t, 1, g.Status().Inflight)
				if tc.lost {
					node.Retire()
				}

				ctx := t.Context()
				if tc.wait == time.Second {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.wait)
					defer cancel()
				}
				start := time.Now()
				result := make(chan error, 1)
				go func() { result <- WaitDrain(ctx, g) }()
				synctest.Wait()
				require.Empty(t, result)
				require.False(t, g.Ready())
				_, err := publish(ctx, nil)
				require.True(t, admission.IsAdmissionRejected(err))

				if tc.wait != 0 {
					err := <-result
					require.ErrorIs(t, err, tc.want)
					if tc.lost {
						require.ErrorIs(t, err, ownership.ErrFenced)
					}
					require.Equal(t, tc.wait, time.Since(start))
				}
				close(release)
				require.NoError(t, <-done)
				if tc.wait == 0 {
					require.ErrorIs(t, <-result, tc.want)
				}
				require.Zero(t, g.Status().Inflight)
				if tc.want == nil {
					require.Equal(t, "drained", g.Status().State)
					require.NoError(t, WaitDrain(ctx, g))
				}
			})
		})
	}
}
