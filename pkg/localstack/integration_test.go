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
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.ReadyURL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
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
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, stack.ReadyURL, nil)
	require.NoError(t, err)
	resp2, err := http.DefaultClient.Do(req2)
	if err == nil {
		_ = resp2.Body.Close()
	}
	require.Error(t, err)
}

func TestLocalStackMultiSIDMultiGateIsolationAndFailover(t *testing.T) {
	t.Parallel()
	stack, err := Start(startup.TopologyOptions{
		Profile:         "SIM",
		Color:           "blue",
		SIDs:            []int64{1, 2},
		GateCount:       4,
		GuildEnabled:    true,
		GuildV2Enabled:  true,
		PaymentDelivery: false,
		TimersEnabled:   true,
		BroadcastMode:   startup.BroadcastModeStatic,
	})
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, stack.Shutdown(ctx))
	}()

	require.Len(t, stack.GateAddrs(), 4)

	// SID 1 broadcast is accepted only by SID 1 gates (indices 0, 2) and rejected by SID 2 gates (indices 1, 3).
	rep1, err := stack.PushAnnouncement(t.Context(), "blue", 1, []byte("sid1-only"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{
		downlink.StatusQueued,
		downlink.StatusRejected,
		downlink.StatusQueued,
		downlink.StatusRejected,
	}, rep1.Results)

	// SID 2 broadcast is accepted only by SID 2 gates (indices 1, 3).
	rep2, err := stack.PushAnnouncement(t.Context(), "blue", 2, []byte("sid2-only"))
	require.NoError(t, err)
	require.Equal(t, []downlink.Status{
		downlink.StatusRejected,
		downlink.StatusQueued,
		downlink.StatusRejected,
		downlink.StatusQueued,
	}, rep2.Results)

	// Stopping one gate isolates failure to that gate while healthy sibling still returns queued.
	stack.gates[0].srv.Stop()
	_ = stack.gates[0].ln.Close()
	repFail, err := stack.PushAnnouncement(t.Context(), "blue", 1, []byte("after-gate0-down"))
	require.NoError(t, err)
	require.Equal(t, downlink.StatusUnknown, repFail.Results[0])
	require.Equal(t, downlink.StatusQueued, repFail.Results[2])
}
