package localstack

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

func TestLocalStackFullLoopbackLifecycle(t *testing.T) {
	t.Parallel()
	stack, err := Start(startup.TopologyOptions{
		Profile:         "DEV",
		Color:           "local",
		SIDs:            []int64{1},
		GateCount:       2,
		GuildEnabled:    true,
		GuildV2Enabled:  true,
		PaymentDelivery: true,
		TimersEnabled:   true,
		BroadcastMode:   startup.BroadcastModeDiscovery,
	})
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, stack.Shutdown(ctx))
	}()

	// 1. Readiness probe returns validated topology metadata.
	resp, err := http.Get(stack.ReadyURL)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var readyDoc map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&readyDoc))
	require.Equal(t, "ready", readyDoc["status"])
	require.Equal(t, float64(2), readyDoc["gates"])

	// 2. Persistent timer wakeup executes inside single-key life.Manager actor.
	stack.TimerReg.Register("localstack_wakeup", func(ctx life.Context, task timers.Task) (timers.Outcome, error) {
		st := ctx.UnsafeObject().(*localState)
		st.mu.Lock()
		st.events = append(st.events, task.TaskKey)
		st.mu.Unlock()
		ctx.Changed()
		return timers.Complete(), nil
	})
	now := time.Now().UTC()
	_, created, err := stack.TimerStore.Schedule(t.Context(), timers.Task{
		Key:   timers.Key{Scope: stack.TimerStore.Scope(), SID: 1, UID: 1001, Kind: "localstack_wakeup", TaskKey: "ord-1"},
		DueAt: now.Add(-time.Second),
	})
	require.NoError(t, err)
	require.True(t, created)

	ran, err := stack.Runner.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, ran)
	require.Equal(t, []string{"ord-1"}, stack.PlayerEvents(1001))

	// Duplicate RunOnce executes zero additional times.
	ranAgain, err := stack.Runner.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 0, ranAgain)

	// 3. Direct loopback broadcast hits both gates cleanly.
	report, err := stack.PushAnnouncement(t.Context(), "local", 1, []byte("hello-localstack"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusQueued}, report.Results)
	require.True(t, report.AllAccepted())
	require.Len(t, stack.GateRecords(0), 1)
	require.Len(t, stack.GateRecords(1), 1)

	// 4. Single-gate partial failure reports exact partial status without dropping healthy gate.
	stack.SetGatePartial(1, true)
	partial, err := stack.PushAnnouncement(t.Context(), "local", 1, []byte("hello-partial"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusQueued, downlink.StatusPartial}, partial.Results)
	require.False(t, partial.AllAccepted())

	// 5. Foreign domain color is strictly rejected by gates.
	rejected, err := stack.PushAnnouncement(t.Context(), "blue", 1, []byte("wrong-color"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{downlink.StatusRejected, downlink.StatusRejected}, rejected.Results)

	// 6. Clean shutdown closes HTTP listener so subsequent probes fail cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, stack.Shutdown(ctx))
	_, err = http.Get(stack.ReadyURL)
	require.Error(t, err)
}
